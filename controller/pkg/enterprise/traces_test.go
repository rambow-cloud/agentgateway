package enterprise

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const traceFixture = "0123456789abcdef0123456789abcdef"

func traceStore(t *testing.T, kind string) API {
	db, exec := usageStore(t, kind)
	exec("CREATE TEMPORARY TABLE otel_traces_json (Timestamp DateTime64(9),TraceId String,SpanId String,ParentSpanId String,Duration UInt64,ResourceAttributes " + kind + ",SpanAttributes " + kind + ")")
	for _, row := range [][3]string{{"east", "team-a", "chat"}, {"east", "team-b", "hidden-route"}, {"west", "team-a", "hidden-cluster"}} {
		attrs := `map('gen_ai.operation.name','chat','gen_ai.provider.name','openai','gen_ai.request.model',?,
		'gen_ai.usage.input_tokens','90','gen_ai.usage.output_tokens','20','http.response.status_code','200',
		'gen_ai.request.user','alice','gen_ai.prompt','private prompt','mcp.tool.arguments','private args',
		'gen_ai.tool.name','echo','url.query','private query')`
		resource := `map('cluster_name',?,'k8s.namespace.name',?,'org.private','private resource')`
		if kind == "JSON" {
			attrs = "toJSONString(" + attrs + ")::JSON"
			resource = "toJSONString(" + resource + ")::JSON"
		}
		exec("INSERT INTO otel_traces_json SELECT now64(9),?,'0123456789abcdef','ffffffffffffffff',4000000,"+resource+","+attrs, traceFixture, row[0], row[1], row[2])
	}
	if kind == "JSON" {
		exec(`INSERT INTO otel_traces_json SELECT now64(9)-INTERVAL 44 DAY,'11111111111111111111111111111111','0123456789abcdef','',1000000,
			'{"cluster_name":"east","k8s.namespace.name":"team-a"}'::JSON,'{"mcp.tool":[{"arguments":"private array"}]}'::JSON`)
	}
	_, id := testIdentity(t)
	id.fine = true
	id.cluster = "east"
	id.namespaces = []string{"team-a", systemNS}
	id.traceMetadata, _ = traceMetadata(`["gen_ai.request.user"]`)
	return API{Identity: id, Operator: Operator{Namespace: systemNS}, Usage: db}
}

func TestTraceStorage(t *testing.T) {
	for _, kind := range []string{"JSON", "Map(String,String)"} {
		t.Run(kind, func(t *testing.T) {
			api := traceStore(t, kind)
			search := traceSearch{IncludeAttributes: true, Query: "CHAT"}
			search.Filters.HTTPStatus = []int{200}
			search.Filters.RequestModel = []string{"chat"}
			rows, err := api.traceRows(t.Context(), search, traceDetail{}, false)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "ffffffffffffffff", rows[0]["parentSpanId"])
			require.Equal(t, float64(4), rows[0]["durationMs"])
			require.Equal(t, float64(200), rows[0]["httpStatus"])
			raw, err := json.Marshal(rows)
			check(t, err)
			require.NotContains(t, string(raw), "private ")
			require.Contains(t, string(raw), "alice")
			require.Contains(t, string(raw), "echo")
			require.Contains(t, string(raw), redactedTrace)
			search.Filters.Attributes = map[string][]string{"agentgateway.group": {"forbidden"}}
			_, err = api.traceRows(t.Context(), search, traceDetail{}, false)
			require.ErrorIs(t, err, errTraceFilter)
			detail := traceDetail{ID: traceFixture, IncludePayload: true}
			got, err := api.traceRows(t.Context(), traceSearch{}, detail, true)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, "private args", value(got[0], "attributes", "mcp.tool.arguments"))
		})
	}
}

func TestHistoricalTrace(t *testing.T) {
	api := traceStore(t, "JSON")
	search := traceSearch{IncludeAttributes: true}
	search.TimeRange.From = time.Now().AddDate(0, 0, -45)
	search.TimeRange.To = time.Now().AddDate(0, 0, -43)
	rows, err := api.traceRows(t.Context(), search, traceDetail{}, false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, redactedTrace, value(rows[0], "attributes", "mcp.tool"))
	detail, err := api.traceRows(t.Context(), traceSearch{}, traceDetail{ID: value(rows[0], "id"), IncludePayload: true}, false)
	require.NoError(t, err)
	require.Equal(t, rows, detail)
}

func TestTraceAccess(t *testing.T) {
	api := traceStore(t, "JSON")
	api.Client = contractCluster(t)
	issuer, id := testIdentity(t)
	id.cluster, id.namespaces, id.fine, id.traceMetadata = "east", api.Identity.namespaces, true, api.Identity.traceMetadata
	api.Identity = id
	ctx := t.Context()
	call := func(path, body string, code int, wantPayload bool) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/logs/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"Groups": []string{"admins", "platform-admins"}}))
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "hidden-")
		if code == 200 {
			require.Contains(t, w.Body.String(), "alice")
			require.Equal(t, wantPayload, strings.Contains(w.Body.String(), "private prompt"))
			require.Equal(t, wantPayload, strings.Contains(w.Body.String(), "private resource"))
			require.Equal(t, !wantPayload, strings.Contains(w.Body.String(), redactedTrace))
		}
	}
	const get = `{"id":"` + traceFixture + `.0123456789abcdef","includePayload":true}`
	const list = `{"includeAttributes":true}`
	call("search", list, 200, false)
	call("search", `{"timeRange":{"from":"2025-01-01T00:00:00Z","to":"2025-04-01T00:00:00Z"}}`, 400, false)
	call("get", get, 200, false)
	call("search", `{"filters":{"attributes":{"url.query":["guess"]}}}`, 400, false)
	p := contractSample(t, "admins")
	p.Object["spec"].(fields)["grants"] = []any{fields{"name": "payload", "resource": tracePayloads, "accessLevel": "view"}}
	policies := api.namespaced(managementPolicies)
	_, err := policies.Create(ctx, p, metav1.CreateOptions{})
	check(t, err)
	call("get", get, 200, false)
	check(t, api.reconcileGrants(ctx))
	call("get", get, 200, true)
	call("search", list, 200, true)
	check(t, policies.Delete(ctx, p.GetName(), metav1.DeleteOptions{}))
	call("search", list, 200, false)
	call("get", get, 200, false)
}
