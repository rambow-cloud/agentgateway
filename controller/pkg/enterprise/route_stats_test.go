package enterprise

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRouteStatistics(t *testing.T) {
	for _, kind := range []string{"JSON", "Map(String,String)"} {
		t.Run(kind, func(t *testing.T) {
			a := traceStore(t, kind)
			a.caller.user = "alice"
			ctx := t.Context()
			for _, r := range [][5]string{{"east", "team-a", "team-a/chat", "200", "route"}, {"east", "team-a", "team-a/chat", "503", "agw.route"}, {"east", "team-a", "team-a/chat", "invalid", "route"}, {"west", "team-a", "team-a/chat", "200", "route"}, {"east", "team-b", "team-a/chat", "200", "route"}, {"east", "team-a", "team-a/other", "200", "route"}} {
				resource := `map('cluster_name',?,'k8s.namespace.name',?)`
				attrs := `map(?,?,'http.request.method','POST','http.response.status_code',?)`
				if kind == "JSON" {
					resource = "toJSONString(" + resource + ")::JSON"
					attrs = "toJSONString(" + attrs + ")::JSON"
				}
				_, err := a.Usage.ExecContext(ctx, "INSERT INTO otel_traces_json SELECT now64(),?,'abcdef0123456789','',5000000,"+resource+","+attrs, traceFixture, r[0], r[1], r[4], r[2], r[3])
				check(t, err)
			}
			window := routeWindow{Routes: []string{"team-a/chat"}, From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Minute)}
			probe := func(status int) *httptest.ResponseRecorder {
				b, err := json.Marshal(window)
				check(t, err)
				w := httptest.NewRecorder()
				a.routeStats(ctx, w, httptest.NewRequest("POST", "/api/inventory/route-stats", bytes.NewReader(b)), func(kind, verb, key string) bool { return verb == "list" || key == "team-a/chat" })
				require.Equal(t, status, w.Code, w.Body.String())
				return w
			}
			require.JSONEq(t, `{"team-a/chat":{"requests":2,"errors":1,"p95Ms":5}}`, probe(200).Body.String())
			window.Routes = []string{"team-a/other"}
			probe(403)
			a.Identity.fine = false
			window.Routes = []string{"team-b/chat"}
			probe(403)
			window.From = window.To.Add(-31 * 24 * time.Hour)
			probe(400)
		})
	}
}
