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

func TestRouteAttributionProxy(t *testing.T) {
	dsn := os.Getenv("AGW_TEST_DIRECTORY_URL")
	if dsn == "" || os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires live proxy and disposable directory with mappings.sql")
	}
	ctx := t.Context()
	directory, err := OpenDirectory(ctx, dsn)
	check(t, err)
	defer directory.Close()
	ledger, err := pgxpool.New(ctx, os.Getenv("AGW_TEST_TENANT_DATABASE_URL"))
	check(t, err)
	defer ledger.Close()
	const cluster = "proxy-test"
	t.Setenv("AGW_DIRECTORY_LOOKUP_URL", dsn)
	t.Setenv("AGW_DIRECTORY_CLUSTER", cluster)
	t.Setenv("BUDGET_BACKEND", "postgres")
	observe := func(snapshot string) {
		_, err := directory.Exec(ctx, `SELECT agw_directory_observe(current_schema(),$1,agw_directory_scan(current_schema(),$1),$2,'{costCenter}')`, cluster, snapshot)
		check(t, err)
	}
	observe(`[{"uid":"original","api_version":"gateway.networking.k8s.io/v1","kind":"HTTPRoute","namespace":"red","name":"chat"}]`)
	var version string
	check(t, directory.QueryRow(ctx, `SELECT agw_directory_map(current_schema(),'a','one',$1,'{original}','costCenter','u',NULL,
		agw_directory_map(current_schema(),'a','one',$1,'{original}','costCenter','u',NULL))#>>'{changes,0,version}'`, cluster).Scan(&version))
	auth, rule := &api.Policy{}, &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[
		{"key":"test-virtual-key-route","metadata":{"virtualKey":"one","agwNative":{"namespace":"red","route":"chat","user":"staff"}}}
	]}}}`), auth))
	check(t, protojson.Unmarshal([]byte(`{"key":"route","traffic":{"budgetEnforcement":{"entries":[{
		"name":"red/shared/route","limitUnit":"Tokens","amount":330,"windowUnit":"Day",
		"alignment":"Fixed","subject":{"legacyBudgetUser":"*"},"blockUnresolved":true,"onExceeded":"Block"
	}]}}}`), rule))
	route := &api.Resource{}
	const key = "test-virtual-key-route"
	runProxy(t, []*api.Policy{auth, rule}, nil, false, func(p proxyProbe) {
		post := func(scope string) string {
			t.Helper()
			require.Equal(t, 200, p.post(key))
			log := p.lastLog()
			require.Equal(t, scope, log["agw.metering.scope"])
			require.Equal(t, "staff", log["agentgateway.legacyBudgetUser"])
			return log["agw.metering.event_id"]
		}
		first := post("resolved")
		route.GetRoute().ResourceUid = "replacement"
		p.update("route", route)
		second := post("unresolved")
		observe("[]")
		route.GetRoute().ResourceUid = "original"
		p.update("route", route)
		third := post("unresolved")
		require.Equal(t, 429, p.post(key))
		eventually(t, func() bool {
			var n int
			check(t, ledger.QueryRow(ctx, `SELECT count(*) FROM agw_usage_events e JOIN agw_usage_attributions a ON a.event_id=e.id JOIN agw_charges c ON c.event_id=e.id
				WHERE c.tokens=110 AND snapshot->>'cluster'=$1 AND (
				(id=$2 AND organization='a' AND workspace='one' AND principal='u' AND snapshot#>>'{assignment,version}'=$3 AND snapshot#>>'{assignment,dimension}'='costCenter')
				OR (id IN ($4,$5) AND organization='' AND workspace='' AND principal='' AND snapshot->'assignment'='null'::jsonb
				AND snapshot->>'uid'=CASE WHEN id=$4 THEN 'replacement' ELSE 'original' END))`, cluster, first, version, second, third).Scan(&n))
			return n == 3
		})
	}, func(defs map[string]string) {
		check(t, protojson.Unmarshal([]byte(defs["route"]), route))
		route.GetRoute().ResourceUid = "original"
		raw, err := protojson.Marshal(route)
		check(t, err)
		defs["route"] = string(raw)
	})
}
