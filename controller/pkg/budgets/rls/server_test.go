package rls

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	descriptor "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type fields = map[string]any
type entry = descriptor.RateLimitDescriptor_Entry
type desc = descriptor.RateLimitDescriptor

func config() []any {
	return []any{
		fields{"key": "agw_budget_tokens", "value": "per-key", "descriptors": []any{
			fields{"key": "team", "value": "engineering", "descriptors": []any{
				fields{"key": "user", "rateLimit": fields{"requestsPerUnit": int64(100), "unit": "DAY"}}}}}},
		fields{"key": "agw_budget_usd", "value": "global", "rateLimit": fields{"requestsPerUnit": int64(18446744073709), "unit": "YEAR"}},
	}
}

func digest(v string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(v))) }
func tokens(who string, n uint64) *desc {
	return &desc{Entries: []*entry{{Key: "agw_budget_tokens", Value: "per-key"}, {Key: "team", Value: digest("engineering")}, {Key: "user", Value: digest(who)}}, HitsAddend: wrapperspb.UInt64(n)}
}

func TestInvalidDescriptor(t *testing.T) {
	s := New(redis.Options{Addr: "127.0.0.1:0"})
	defer s.Close()
	require.NoError(t, s.Replace("a", config()))
	require.Error(t, s.Replace("a", []any{nil}))
	require.Error(t, s.Replace("a", append(config(), config()[0])))
	_, present := s.domains.Load("a")
	require.False(t, present)
	require.NoError(t, s.Replace("a", config()))
	a := tokens("one", 0)
	b := tokens("two", 2)
	b.Entries[1].Value = digest("other-team")
	c := tokens("three", 1)
	c.HitsAddend = nil
	d := tokens("four", 1)
	d.Entries[2].Value = "sensitive"
	for _, bad := range [][]*desc{nil, {nil}, {a, a}, {a, b}, {c}, {d}} {
		_, err := s.ShouldRateLimit(t.Context(), &v3.RateLimitRequest{Domain: "a", Descriptors: bad})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	_, err := s.ShouldRateLimit(t.Context(), &v3.RateLimitRequest{Domain: "a", Descriptors: []*desc{a}})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NotContains(t, err.Error(), "127.0.0.1")
}

func TestRedisBudgets(t *testing.T) {
	addr := os.Getenv("AGW_TEST_REDIS")
	if addr == "" {
		t.Skip("set AGW_TEST_REDIS to a disposable Redis host:port")
	}
	uid := uuid.NewString()
	s := New(redis.Options{Addr: addr})
	defer s.Close()
	require.NoError(t, s.Replace(uid, config()))
	grpcServer := grpc.NewServer()
	v3.RegisterRateLimitServiceServer(grpcServer, s)
	listener := bufconn.Listen(1 << 20)
	go grpcServer.Serve(listener)
	defer grpcServer.Stop()
	conn, err := grpc.NewClient("passthrough:///rls", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer conn.Close()
	client := v3.NewRateLimitServiceClient(conn)
	ctx := t.Context()
	call := func(ds ...*desc) *v3.RateLimitResponse {
		t.Helper()
		resp, err := client.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: uid, Descriptors: ds})
		require.NoError(t, err)
		return resp
	}
	usd := func(n uint64) *desc {
		return &desc{Entries: []*entry{{Key: "agw_budget_usd", Value: "global"}}, HitsAddend: wrapperspb.UInt64(n)}
	}
	const maxUSD = 18446744073709 * 1_000_000
	const ok, over = v3.RateLimitResponse_OK, v3.RateLimitResponse_OVER_LIMIT
	probe := tokens("alice", 0)
	_, r, err := parse(config()[0])
	require.NoError(t, err)
	key := r.counterKey(uid, probe.Entries)
	require.Equal(t, ok, call(probe, usd(0)).OverallCode)
	require.Zero(t, s.db.Exists(ctx, key).Val())
	require.Equal(t, ok, call(tokens("alice", 95), usd(maxUSD-1)).OverallCode)
	require.Equal(t, ok, call(probe, usd(0)).OverallCode)
	resp := call(tokens("alice", 10), usd(1))
	require.Equal(t, over, resp.OverallCode)
	require.Equal(t, over, resp.Statuses[0].Code)
	require.Equal(t, over, resp.Statuses[1].Code)
	require.Equal(t, "00000000000000000105", s.db.Get(ctx, key).Val())
	require.Positive(t, s.db.TTL(ctx, key).Val())
	require.LessOrEqual(t, s.db.TTL(ctx, key).Val(), 24*time.Hour)
	require.Equal(t, over, call(usd(math.MaxUint64)).OverallCode)
	resp = call(tokens("bob", 0), usd(0))
	require.Equal(t, ok, resp.Statuses[0].Code)
	require.Equal(t, over, resp.Statuses[1].Code)
	require.NoError(t, s.Replace(uid, config()))
	require.Equal(t, over, call(probe).OverallCode)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			_, err := client.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: uid, Descriptors: []*desc{tokens("alice", 1)}})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, "00000000000000000137", s.db.Get(ctx, key).Val())
	require.NoError(t, s.db.PExpire(ctx, key, time.Millisecond).Err())
	require.Eventually(t, func() bool { return s.db.Exists(ctx, key).Val() == 0 }, time.Second, 10*time.Millisecond)
	require.Equal(t, ok, call(probe).OverallCode)
	require.NoError(t, s.Replace(uid, nil))
	_, err = client.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: uid, Descriptors: []*desc{probe}})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestDomainExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	key := make([]byte, 32)
	signed := sign(key, "budget", slot(now))
	for _, age := range []time.Duration{-Rotation, 0, Rotation, 2 * Rotation} {
		_, ok := valid(key, signed, now.Add(age))
		require.Equal(t, age == 0 || age == Rotation, ok)
	}
}
