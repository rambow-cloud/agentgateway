package rls

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Domain is a bearer capability for one budget, delivered only over
// authenticated xDS. Keep it out of logs and configuration dumps.
func Domain(key []byte, uid string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(uid))
	return uid + "." + hex.EncodeToString(mac.Sum(nil))
}

// Require an installation-specific signature before looking up the UID.
// Signing key rotations do not change the underlying Redis counter keys.
type Authorized struct {
	*Server
	Key []byte
}

func (s Authorized) ShouldRateLimit(ctx context.Context, req *v3.RateLimitRequest) (*v3.RateLimitResponse, error) {
	uid, _, ok := strings.Cut(req.GetDomain(), ".")
	if len(s.Key) < 32 || !ok || uid == "" || len(uid) > 128 || !hmac.Equal([]byte(req.Domain), []byte(Domain(s.Key, uid))) {
		return nil, status.Error(codes.PermissionDenied, "invalid budget authorization")
	}
	return s.Server.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: uid, Descriptors: req.Descriptors, HitsAddend: req.HitsAddend})
}
