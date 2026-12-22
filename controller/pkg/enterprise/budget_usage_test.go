package enterprise

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/agentgateway/agentgateway/controller/pkg/enterprise/usage"
	"github.com/stretchr/testify/require"
)

func TestBudgetEntryID(t *testing.T) {
	// Same fixture as the native proxy delivery test.
	entry := fields{"name": "team", "subject": fields{"group": "platform"}, "limit": fields{"unit": "Tokens"}, "window": fields{"unit": "Month", "alignment": "Calendar", "timeZone": "America/Los_Angeles"}}
	require.Equal(t, "kubernetes:b370d08440296d98372c6608c015d04975710a4403a53f36cdbdf3943f4db08a", entryID("team-b", "team-budgets", entry))
	entry = fields{"name": "test", "subject": fields{"x": "\u2028\\u2029\u2029<&>"}, "limit": fields{"unit": "USD"}, "window": fields{"unit": "Day"}}
	require.Equal(t, "kubernetes:18c61aea2d9ad937f9efb2d182687e4a37f8d7ec300bf8e716378434669af59d", entryID("a", "b", entry))
}

func TestBudgetUsage(t *testing.T) {
	for _, kind := range []string{"Map(String,String)", "JSON"} {
		t.Run(kind, func(t *testing.T) { checkUsage(t, kind) })
	}
}

func usageStore(t *testing.T, kind string) (*sql.DB, func(string, ...any)) {
	t.Helper()
	if os.Getenv("AGW_TEST_CLICKHOUSE") != "1" {
		t.Skip("set AGW_TEST_CLICKHOUSE=1 for isolated localhost:19009")
	}
	files := fstest.MapFS{}
	for k, v := range map[string]string{"address": "127.0.0.1", "port": "19009", "database": "default", "username": "default", "password": ""} {
		files[k] = &fstest.MapFile{Data: []byte(v)}
	}
	db, err := usage.Open(files, 1, 1)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	exec("CREATE TEMPORARY TABLE otel_logs_json (Timestamp DateTime64(9), ResourceAttributes " + kind + ", LogAttributes " + kind + ")")
	return db, exec
}

func checkUsage(t *testing.T, kind string) {
	db, exec := usageStore(t, kind)
	ctx := t.Context()
	now := time.Now()
	bounds := budgetWindow(now, "Day", "", "")
	entry := fields{"name": "daily", "subject": fields{"user": "*"}, "window": fields{"unit": "Day"}, "limit": fields{"unit": "USD", "amount": int64(1)}}
	row := fields{"id": "payments", "namespace": "billing", "partial": false, "enforced": "True", "value": fields{"budgets": []fields{entry}}}
	id := entryID("billing", "payments", entry)
	add := func(cluster, event, scope, amount string) {
		data, err := json.Marshal([]fields{{"entry": id, "event": event, "scope": scope, "amount": amount, "start": bounds["start"], "end": bounds["end"]}})
		require.NoError(t, err)
		if kind == "JSON" {
			exec("INSERT INTO otel_logs_json SELECT now64(),toJSONString(map('cluster_name',?))::JSON,toJSONString(map('agw.ai.budgets.charges',?))::JSON", cluster, string(data))
		} else {
			exec("INSERT INTO otel_logs_json SELECT now64(),map('cluster_name',?),map('agw.ai.budgets.charges',?)", cluster, string(data))
		}
	}
	add("other", "cross", "alice", "100")
	add("prod", "one", "alice", "0.400000001")
	add("prod", "one", "alice", "0.400000001")
	add("prod", "two", "alice", "0.6")
	add("prod", "tiny1", "alice", "0.0000000005")
	add("prod", "tiny2", "alice", "0.0000000005")
	add("prod", "three", "bob", "0.7")
	rows := []fields{row}
	require.NoError(t, addBudgetUsage(ctx, db, "prod", rows, now))
	daily := row["entryUsage"].(fields)["daily"].(fields)
	require.Equal(t, "1.000000002", daily["used"])
	require.Equal(t, "0", daily["remaining"])
	require.Equal(t, true, daily["exceeded"])
	require.Equal(t, uint64(2), daily["subjects"])
	require.Positive(t, daily["observed"])
	delete(row, "entryUsage")
	for _, key := range []string{"namespace", "partial", "enforced"} {
		old := row[key]
		row[key] = map[string]any{"namespace": "other", "partial": true, "enforced": "False"}[key]
		require.NoError(t, addBudgetUsage(ctx, db, "prod", rows, now))
		require.NotContains(t, row, "entryUsage")
		row[key] = old
	}
	require.NoError(t, addBudgetUsage(ctx, db, "prod", rows, now.Add(24*time.Hour)))
	require.NotContains(t, row, "entryUsage")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, addBudgetUsage(canceled, db, "prod", rows, now))
	require.NotContains(t, row, "entryUsage")
}
