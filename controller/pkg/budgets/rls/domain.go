package rls

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const Rotation = 2 * time.Minute

func slot(now time.Time) int64 { return now.Unix() / int64(Rotation.Seconds()) }

// Domain is a bearer capability for one budget, delivered only over
// authenticated xDS. Keep it out of logs and configuration dumps.
func Domain(key []byte, uid string) string {
	return sign(key, uid, slot(time.Now()))
}
func sign(key []byte, uid string, epoch int64) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(strconv.FormatInt(epoch, 10) + "/"))
	mac.Write([]byte(uid))
	return uid + "." + hex.EncodeToString(mac.Sum(nil))
}

// One previous slot allows a rolling xDS refresh without an admission gap.
// Withdrawal stops renewal, including for a disconnected proxy.
func valid(key []byte, domain string, now time.Time) (string, bool) {
	uid, _, ok := strings.Cut(domain, ".")
	if len(key) < 32 || !ok || uid == "" || len(uid) > 128 {
		return "", false
	}
	current := slot(now)
	for _, epoch := range []int64{current, current - 1} {
		if hmac.Equal([]byte(domain), []byte(sign(key, uid, epoch))) {
			return uid, true
		}
	}
	return "", false
}

// Require an installation-specific signature before looking up the UID.
// Signing key rotations do not change the underlying Redis counter keys.
type Authorized struct {
	*Server
	Key []byte
}

func (s Authorized) ShouldRateLimit(ctx context.Context, req *v3.RateLimitRequest) (*v3.RateLimitResponse, error) {
	uid, ok := valid(s.Key, req.GetDomain(), time.Now())
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "invalid budget authorization")
	}
	return s.Server.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: uid, Descriptors: req.Descriptors, HitsAddend: req.HitsAddend})
}
