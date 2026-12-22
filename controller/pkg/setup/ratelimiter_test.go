package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"

	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/enterprise"
)

func TestRedisOptions(t *testing.T) {
	t.Setenv("REDIS_URL", "ext-cache:6379")
	t.Setenv("REDIS_DB", "2")
	t.Setenv("REDIS_SOCKET_TYPE", "tcp")
	path := t.TempDir() + "/ca.crt"
	ca, _, err := generateCA("test")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, ca, 0600))
	t.Setenv("REDIS_CA_CERT", path)
	opts, err := redisOptions()
	require.NoError(t, err)
	require.Equal(t, 2, opts.DB)
	require.Equal(t, "ext-cache", opts.TLSConfig.ServerName)
	require.False(t, opts.TLSConfig.InsecureSkipVerify)
	for _, addr := range []string{"secret@db:6379", "redis://db:6379", "db", "db:0", ":6379"} {
		t.Setenv("REDIS_URL", addr)
		_, err = redisOptions()
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestRateLimiterTLS(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	fakeClient := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		{Group: "enterpriseagentgateway.solo.io", Version: "v1alpha1", Resource: "enterpriseagentgatewaybudgets"}: "EnterpriseAgentgatewayBudgetList",
		{Group: "ratelimit.solo.io", Version: "v1alpha1", Resource: "ratelimitconfigs"}:                           "RateLimitConfigList",
	})
	op := enterprise.Operator{Client: fakeClient, Namespace: "controller"}
	ca, private, err := generateCA("test")
	require.NoError(t, err)
	pem, key, err := generateLeafFromCA(ca, private, []string{"rate-limiter.controller.svc"})
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(pem, key)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	rpc, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	health, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service := rls.Authorized{Server: rls.New(redis.Options{Addr: "127.0.0.1:0"}), Key: []byte(strings.Repeat("k", 32))}
	defer service.Close()
	done := make(chan error, 1)
	go func() { done <- serveRateLimiter(ctx, op, service, cert, rpc, health) }()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+health.Addr().String()+"/ready", nil)
		if err != nil {
			return false
		}
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	}, 5*time.Second, 20*time.Millisecond)
	conn, err := grpc.NewClient("passthrough:///"+rpc.Addr().String(), grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(roots, "rate-limiter.controller.svc")))
	require.NoError(t, err)
	defer conn.Close()
	svc := v3.NewRateLimitServiceClient(conn)
	domain := rls.Domain(service.Key, "first")
	for _, bad := range []string{"", "first", strings.Replace(domain, "first", "second", 1), rls.Domain([]byte("wrong"), "first")} {
		_, err = svc.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: bad})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.NotContains(t, err.Error(), domain)
	}
	_, err = svc.ShouldRateLimit(ctx, &v3.RateLimitRequest{Domain: domain})
	require.Equal(t, codes.NotFound, status.Code(err))
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, http.ErrServerClosed)
	case <-time.After(3 * time.Second):
		t.Fatal("rate limiter failed to shut down")
	}
}
