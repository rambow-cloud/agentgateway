package enterprise

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"k8s.io/client-go/util/cert"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
)

// A real proxy sends read-only checks before forwarding requests and only
// debits the matched entries when the provider reports response usage.
func TestRLSProxy(t *testing.T) {
	addr := os.Getenv("AGW_TEST_REDIS")
	if addr == "" || os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires the live proxy fixture and disposable Redis")
	}
	pem, key, err := cert.GenerateSelfSignedCertKey("127.0.0.1", nil, nil)
	check(t, err)
	pair, err := tls.X509KeyPair(pem, key)
	check(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	signingKey := []byte(uuid.NewString())
	uid := uuid.NewString()
	db := rls.New(redis.Options{Addr: addr})
	defer db.Close()
	owner := contractSample(t, "budget")
	items := objects(owner.Object["spec"].(fields), "budgets")
	budget := &api.BudgetEnforcement{Rls: &api.BudgetEnforcement_RateLimitService{Address: "https://" + lis.Addr().String(), CaCert: pem}}
	for i, item := range items {
		name := []string{"per-model", "global"}[i]
		action := []string{"Block", "Audit"}[i]
		item["name"] = name
		item["limit"] = fields{"amount": int64(100), "unit": "Tokens"}
		delete(item, "subject")
		entry := &api.BudgetEnforcement_Entry{Name: "team-b/team-budgets/" + name, LimitUnit: "Tokens", Amount: 100, WindowUnit: "Day", Alignment: "Fixed", OnExceeded: action, RlsDomain: rls.Domain(signingKey, uid)}
		if i == 0 {
			item["subject"] = fields{"model": "*"}
			entry.Subject = map[string]string{"model": "*"}
		}
		budget.Entries = append(budget.Entries, entry)
	}
	generated := rateLimitSpec(owner, map[string]string{"model": "llm.requestModel"})
	check(t, db.Replace(uid, generated["raw"].(fields)["descriptors"].([]any)))
	type event struct {
		code  codes.Code
		hits  []uint64
		model string
	}
	events := make(chan event, 32)
	server := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&pair)), grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		e := event{code: status.Code(err)}
		for _, d := range req.(*v3.RateLimitRequest).Descriptors {
			e.hits = append(e.hits, d.GetHitsAddend().GetValue())
			if len(d.Entries) == 2 {
				e.model = d.Entries[1].Value
			}
		}
		events <- e
		return resp, err
	}))
	v3.RegisterRateLimitServiceServer(server, rls.Authorized{Server: db, Key: signingKey})
	go server.Serve(lis)
	defer server.Stop()
	auth := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[{"key":"test-virtual-key"}]}}}`), auth))
	policy := &api.Policy{Key: "rls", Kind: &api.Policy_Traffic{Traffic: &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_BudgetEnforcement{BudgetEnforcement: budget}}}}
	before := []*api.Policy{auth, policy}
	expect := func(code codes.Code, n uint64) {
		t.Helper()
		select {
		case e := <-events:
			require.Equal(t, code, e.code)
			require.Equal(t, []uint64{n, n}, e.hits)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("gpt-4o-mini"))), e.model)
		case <-time.After(4 * time.Second):
			t.Fatalf("missing RLS call for %d hits", n)
		}
	}
	t.Setenv("BUDGET_BACKEND", "rls")
	runProxy(t, before, nil, false, func(post func(string) int, calls *atomic.Int32, install, rejectOld func([]*api.Policy)) {
		send := func() int { return post("test-virtual-key") }
		require.Equal(t, 200, send())
		expect(codes.OK, 0)
		expect(codes.OK, 110)
		require.Equal(t, 429, send())
		expect(codes.OK, 0)
		require.Equal(t, int32(1), calls.Load())
		// During the Helm upgrade both replicas receive the same snapshot.
		// Exhausted Redis counters stay in effect on the old proxy. A new
		// Postgres proxy starts at zero, without a single RLS call.
		mixed := proto.CloneOf(policy)
		mixed.GetTraffic().GetBudgetEnforcement().Rollout = true
		rollout := []*api.Policy{auth, mixed}
		install(rollout)
		require.Equal(t, 429, send())
		expect(codes.OK, 0)
		t.Setenv("BUDGET_BACKEND", "postgres")
		runProxy(t, rollout, nil, false, func(current func(string) int, forwarded *atomic.Int32, update, rejectNew func([]*api.Policy)) {
			ctx := t.Context()
			pool, err := pgxpool.New(ctx, os.Getenv("AGW_TEST_TENANT_DATABASE_URL"))
			check(t, err)
			defer pool.Close()
			count := func() int {
				var n int
				check(t, pool.QueryRow(ctx, "SELECT count(*) FROM budget_usage WHERE used_amount > 0").Scan(&n))
				return n
			}
			rejectNew(before)
			require.Zero(t, count())
			require.Equal(t, 200, current("test-virtual-key"))
			eventually(t, func() bool { return count() == 2 })
			var sum int
			check(t, pool.QueryRow(ctx, "SELECT sum(used_amount) FROM budget_usage").Scan(&sum))
			require.Equal(t, 220, sum)
			require.Equal(t, 429, current("test-virtual-key"))
			pg := proto.CloneOf(policy)
			projected := pg.GetTraffic().GetBudgetEnforcement()
			projected.Rls = nil
			for _, entry := range projected.Entries {
				entry.RlsDomain = ""
			}
			rejectOld([]*api.Policy{auth, pg})
			update([]*api.Policy{auth, pg})
			require.Equal(t, 429, current("test-virtual-key"))
			require.Equal(t, int32(1), forwarded.Load())
			require.Empty(t, events)
			require.Equal(t, 429, send())
			expect(codes.OK, 0)
			t.Log("rollout: old Redis proxy 429, Postgres 0 -> 2 x 110, PostgreSQL-only 429, no duplicate RLS calls")
		})
		// Roll back while the original Redis instance is still available.
		install(before)
		require.Equal(t, 429, send())
		expect(codes.OK, 0)
		audit := proto.CloneOf(policy)
		audit.GetTraffic().GetBudgetEnforcement().Entries[0].OnExceeded = "Audit"
		install([]*api.Policy{auth, audit})
		require.Equal(t, 200, send())
		expect(codes.OK, 0)
		expect(codes.OK, 110)
		install(before)
		check(t, db.Close())
		require.Equal(t, 200, send())
		expect(codes.Unavailable, 0)
		expect(codes.Unavailable, 110)
		server.Stop()
		require.Equal(t, 200, send())
		require.Equal(t, int32(4), calls.Load())
		t.Log("RLS: 110/100 completed, Block 429 before provider, Audit 200, Redis offline 200, RLS offline 200")
	})
}
