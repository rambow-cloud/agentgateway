package enterprise

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	desc "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestRLSController(t *testing.T) {
	addr := os.Getenv("AGW_TEST_REDIS")
	if addr == "" {
		t.Skip("set AGW_TEST_REDIS to disposable host:port")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	op := Operator{Client: contractCluster(t), Namespace: systemNS}
	s := rls.New(redis.Options{Addr: addr})
	defer s.Close()
	cm, err := op.namespaced(configMaps).Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "attributes: [{id: virtualKey, expression: apiKey.id}]"}}}, metav1.CreateOptions{})
	check(t, err)
	budgets := op.namespaced(enterpriseBudgets)
	b, err := budgets.Create(ctx, contractSample(t, "budget"), metav1.CreateOptions{})
	check(t, err)
	ctrl := BudgetStatusController{Operator: op, limits: cache.NewStore(cache.MetaNamespaceKeyFunc)}
	spec := rateLimitSpec(b, rlsExpressions(cm))
	config, err := ctrl.applyRateLimit(ctx, b, spec)
	check(t, err)
	configs := op.namespaced(rateLimitConfigs)
	unrelated := config.DeepCopy()
	unrelated.SetResourceVersion("")
	unrelated.SetUID("")
	unrelated.SetName("other")
	_, err = configs.Create(ctx, unrelated, metav1.CreateOptions{})
	check(t, err)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- op.RunRateLimitConfigs(ctx, s.Replace, func() { close(ready) }) }()
	select {
	case <-ready:
	case <-time.After(15 * time.Second):
		t.Fatal("RLS not ready")
	}
	wait := func(want string) {
		t.Helper()
		require.Eventually(t, func() bool {
			current, e := configs.Get(ctx, config.GetName(), metav1.GetOptions{})
			if e != nil {
				return false
			}
			st, _ := current.Object["status"].(fields)
			if st["state"] != want || st["observedGeneration"] != current.GetGeneration() {
				return false
			}
			config = current
			return true
		}, 10*time.Second, 50*time.Millisecond, want)
	}
	req := &v3.RateLimitRequest{Domain: string(b.GetUID()), Descriptors: []*desc.RateLimitDescriptor{{
		Entries: []*desc.RateLimitDescriptor_Entry{{Key: "agw_budget_tokens", Value: "alice-daily-tokens"}, {Key: "virtualKey", Value: fmt.Sprintf("%x", sha256.Sum256([]byte("alice")))}}},
	}}
	call := func(amount uint64) (*v3.RateLimitResponse, error) {
		req.Descriptors[0].HitsAddend = wrapperspb.UInt64(amount)
		return s.ShouldRateLimit(ctx, req)
	}
	wait("ACCEPTED")
	out, err := call(99999)
	check(t, err)
	require.Equal(t, v3.RateLimitResponse_OK, out.OverallCode)
	config.Object["spec"] = fields{"raw": fields{"descriptors": []any{fields{"key": "untrusted"}}}}
	_, err = configs.Update(ctx, config, metav1.UpdateOptions{})
	check(t, err)
	wait("REJECTED")
	_, err = call(1)
	require.Equal(t, codes.NotFound, status.Code(err))
	config.Object["spec"] = spec
	_, err = configs.Update(ctx, config, metav1.UpdateOptions{})
	check(t, err)
	wait("ACCEPTED")
	out, err = call(0)
	check(t, err)
	require.Equal(t, v3.RateLimitResponse_OK, out.OverallCode)
	out, err = call(1)
	check(t, err)
	require.Equal(t, v3.RateLimitResponse_OVER_LIMIT, out.OverallCode)
	other, err := configs.Get(ctx, "other", metav1.GetOptions{})
	check(t, err)
	require.NotContains(t, other.Object, "status")
	check(t, budgets.Delete(ctx, b.GetName(), metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, e := call(0)
		return status.Code(e) == codes.NotFound
	}, 10*time.Second, 50*time.Millisecond)
	cancel()
	check(t, <-done)
}
