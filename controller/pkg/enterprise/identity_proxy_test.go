package enterprise

import (
	"crypto/sha256"
	"fmt"
	"os"
	"testing"

	"github.com/agentgateway/agentgateway/api"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

// Keep the virtual key name fixed across both a rotation and a change of owner.
// Use the event ID emitted by the real proxy, never timestamps or row order.
func TestIdentitySnapshotProxy(t *testing.T) {
	if os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires live proxy")
	}
	t.Setenv("BUDGET_BACKEND", "postgres")
	rule := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"identity","traffic":{"budgetEnforcement":{"entries":[{
        "name":"red/shared/identity","limitUnit":"Tokens","amount":220,"windowUnit":"Day",
        "alignment":"Fixed","subject":{"legacyBudgetUser":"*"},"blockUnresolved":true,"onExceeded":"Block"
    }]}}}`), rule))
	policies := func(key, user string) []*api.Policy {
		auth := &api.Policy{}
		check(t, protojson.Unmarshal([]byte(fmt.Sprintf(`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[
			{"key":%q,"metadata":{"virtualKey":"one","agwNative":{"namespace":"red","route":"chat","user":%q}}},
			{"key":"test-virtual-key-unmapped","metadata":{"virtualKey":"two"}}
		]}}}`, key, user)), auth))
		return []*api.Policy{auth, rule}
	}
	const old, rotated = "test-virtual-key-old", "test-virtual-key-rotated"
	runProxy(t, policies(old, "staff"), nil, false, func(p proxyProbe) {
		ctx := t.Context()
		pool, err := pgxpool.New(ctx, os.Getenv("AGW_TEST_TENANT_DATABASE_URL"))
		check(t, err)
		defer pool.Close()
		events := map[string]string{}
		paid := func(key, user string) {
			t.Helper()
			require.Equal(t, 200, p.post(key))
			log := p.lastLog()
			id := log["agw.metering.event_id"]
			require.NotEmpty(t, id)
			require.NotContains(t, events, id)
			require.Equal(t, "resolved", log["agw.metering.scope"])
			require.Equal(t, user, log["agentgateway.legacyBudgetUser"])
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(`{"legacyBudgetUser":"apiKey.agwNative.user"}`))), log["agw.dimensions.revision"])
			require.NotEmpty(t, log["agw.ai.budgets.charges"])
			events[id] = user
		}
		paid(old, "staff")
		p.install(policies(rotated, "staff"))
		require.Equal(t, 401, p.post(old))
		paid(rotated, "staff")
		require.Equal(t, 429, p.post(rotated))
		p.install(policies(rotated, "renamed"))
		paid(rotated, "renamed")
		require.Equal(t, 403, p.post("test-virtual-key-unmapped"))
		unmapped := p.lastLog()
		require.Empty(t, unmapped["agw.ai.budgets.charges"])
		require.Empty(t, unmapped["agentgateway.legacyBudgetUser"])
		require.Equal(t, "unresolved", unmapped["agw.metering.scope"])
		require.Equal(t, int32(3), p.calls.Load())
		for id, user := range events {
			eventually(t, func() bool {
				var ok bool
				check(t, pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agw_usage_events JOIN agw_charges ON event_id=id
					WHERE id=$1 AND organization='red' AND workspace='chat' AND principal=$2 AND tokens=110)`, id, user).Scan(&ok))
				return ok
			})
		}
	})
}
