// Package rls implements the deprecated fixed-window budget backend.
package rls

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	descriptor "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

//go:embed counter.lua
var counter string
var spend = redis.NewScript(counter)

type rule struct {
	key        string
	limit      uint64
	period     int64
	dimensions []dimension
}

type dimension struct{ key, hash string }

type Server struct {
	v3.UnimplementedRateLimitServiceServer
	db      *redis.Client
	domains sync.Map // budget UID -> immutable map of entry names to rules
}

func New(opts redis.Options) *Server {
	// A lost reply must never result in a second debit.
	opts.MaxRetries = -1
	opts.DialerRetries = 1
	opts.ContextTimeoutEnabled = true
	return &Server{db: redis.NewClient(&opts)}
}

func (s *Server) Close() error { return s.db.Close() }

var errConfig = errors.New("invalid budget descriptors")

// Replace accepts only the generated descriptor trees of an authenticated
// owner. The caller verifies the complete spec against the budget first.
func (s *Server) Replace(uid string, descriptors []any) error {
	rules := map[string]rule{}
	for _, raw := range descriptors {
		name, r, err := parse(raw)
		if err != nil || rules[name].key != "" {
			s.domains.Delete(uid)
			return errConfig
		}
		rules[name] = r
	}
	if len(rules) == 0 {
		s.domains.Delete(uid)
	} else {
		s.domains.Store(uid, rules)
	}
	return nil
}

func parse(raw any) (string, rule, error) {
	node, _ := raw.(map[string]any)
	name, _ := node["value"].(string)
	key, _ := node["key"].(string)
	r := rule{key: key}
	if name == "" {
		return "", r, errConfig
	}
	for node["descriptors"] != nil {
		next, _ := node["descriptors"].([]any)
		if len(next) != 1 {
			return "", r, errConfig
		}
		node, _ = next[0].(map[string]any)
		k, _ := node["key"].(string)
		if k == "" {
			return "", r, errConfig
		}
		dim := dimension{key: k}
		if value, found := node["value"]; found {
			v, ok := value.(string)
			if !ok {
				return "", r, errConfig
			}
			dim.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(v)))
		}
		r.dimensions = append(r.dimensions, dim)
	}
	limit, _ := node["rateLimit"].(map[string]any)
	unit, _ := limit["unit"].(string)
	r.period = map[string]int64{"DAY": 1, "WEEK": 7, "MONTH": 30, "YEAR": 365}[unit] * 86400
	amount, _ := limit["requestsPerUnit"].(int64)
	if r.period == 0 || amount < 1 {
		return "", r, errConfig
	}
	switch {
	case key == "agw_budget_tokens" && amount <= 4294967295:
		r.limit = uint64(amount)
	case key == "agw_budget_usd" && amount <= 18446744073709:
		r.limit = uint64(amount) * 1_000_000
	default:
		return "", r, errConfig
	}
	return name, r, nil
}

// The proxy sends digests of dimension values, never a credential. Hash
// the qualified descriptor again to keep Redis keys opaque and bounded.
func (r rule) counterKey(uid string, entries []*descriptor.RateLimitDescriptor_Entry) string {
	if r.key == "" || len(entries) != len(r.dimensions)+1 || entries[0].GetKey() != r.key {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s/%s/%s/%d", uid, r.key, entries[0].GetValue(), r.period)
	for i, d := range r.dimensions {
		item := entries[i+1]
		v := item.GetValue()
		if item.GetKey() != d.key || len(v) != 64 || strings.ToLower(v) != v || (d.hash != "" && d.hash != v) {
			return ""
		}
		if _, err := hex.DecodeString(v); err != nil {
			return ""
		}
		fmt.Fprintf(h, "/%s/%s", d.key, v)
	}
	return fmt.Sprintf("agw:budget:%x", h.Sum(nil))
}

func (s *Server) ShouldRateLimit(ctx context.Context, req *v3.RateLimitRequest) (*v3.RateLimitResponse, error) {
	domain, found := s.domains.Load(req.GetDomain())
	if !found {
		return nil, status.Error(codes.NotFound, "budget unavailable")
	}
	rules := domain.(map[string]rule)
	invalid := status.Error(codes.InvalidArgument, "invalid budget request")
	if req.HitsAddend != 0 || len(req.Descriptors) == 0 || len(req.Descriptors) > len(rules) {
		return nil, invalid
	}
	keys := make([]string, 0, len(req.Descriptors))
	args := make([]any, 0, len(req.Descriptors)*3)
	seen := map[string]bool{}
	for _, d := range req.Descriptors {
		if d.GetHitsAddend() == nil || d.Limit != nil || len(d.Entries) == 0 {
			return nil, invalid
		}
		name := d.Entries[0].GetValue()
		r := rules[name]
		key := r.counterKey(req.Domain, d.Entries)
		if key == "" || seen[name] {
			return nil, invalid
		}
		seen[name] = true
		keys = append(keys, key)
		// Zero is an explicit read-only probe. Nonzero values are final
		// response usage, in tokens or millionths of a dollar.
		debit := "0"
		if n := d.HitsAddend.Value; n > 0 {
			debit = fmt.Sprintf("%020d", n)
		}
		args = append(args, debit, fmt.Sprintf("%020d", r.limit), r.period)
	}
	over, err := spend.Run(ctx, s.db, keys, args...).Int64Slice()
	if err != nil || len(over) != len(keys) {
		return nil, status.Error(codes.Unavailable, "budget store unavailable")
	}
	out := &v3.RateLimitResponse{OverallCode: v3.RateLimitResponse_OK}
	for _, v := range over {
		code := v3.RateLimitResponse_OK
		if v != 0 {
			code = v3.RateLimitResponse_OVER_LIMIT
			out.OverallCode = code
		}
		out.Statuses = append(out.Statuses, &v3.RateLimitResponse_DescriptorStatus{Code: code})
	}
	return out, nil
}
