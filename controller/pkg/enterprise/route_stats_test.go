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
				attrs := `map('gateway','team-a/ingress',?,?,'http.request.method','POST','http.response.status_code',?)`
				if kind == "JSON" {
					resource = "toJSONString(" + resource + ")::JSON"
					attrs = "toJSONString(" + attrs + ")::JSON"
				}
				age, duration := 0, 5000000
				if r[2] == "team-a/other" {
					age, duration = 1800, 27000000
				}
				_, err := a.Usage.ExecContext(ctx, "INSERT INTO otel_traces_json SELECT now64()-toIntervalSecond(?),?,'abcdef0123456789','',?,"+resource+","+attrs, age, traceFixture, duration, r[0], r[1], r[4], r[2], r[3])
				check(t, err)
			}
			window := routeWindow{Routes: []string{"team-a/chat"}, From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Minute)}
			gatewayRead := true
			probe := func(status int) *httptest.ResponseRecorder {
				b, err := json.Marshal(window)
				check(t, err)
				w := httptest.NewRecorder()
				a.routeStats(ctx, w, httptest.NewRequest("POST", "/api/inventory/route-stats", bytes.NewReader(b)), func(kind, verb, key string) bool {
					return verb == "list" && (kind != "traffic.gateway" || gatewayRead) || key == "team-a/chat"
				})
				require.Equal(t, status, w.Code, w.Body.String())
				return w
			}
			require.JSONEq(t, `{"team-a/chat":{"requests":2,"errors":1,"p95Ms":5}}`, probe(200).Body.String())
			window.Series = true
			var result map[string]struct {
				MedianMs, P95Ms float64
				Requests        int
				Series          []struct {
					At               int64
					Requests, Errors int
					P95Ms            float64
				}
			}
			check(t, json.Unmarshal(probe(200).Body.Bytes(), &result))
			route := result["team-a/chat"]
			require.Equal(t, 5.0, route.MedianMs)
			require.Len(t, route.Series, 1)
			point := route.Series[0]
			require.Equal(t, 2, point.Requests)
			require.Equal(t, 1, point.Errors)
			require.Equal(t, 5.0, point.P95Ms)
			require.GreaterOrEqual(t, point.At, window.From.UnixMilli())
			require.Less(t, point.At, window.To.UnixMilli())
			window.Routes = []string{"team-a/chat", "team-a/other"}
			probe(400)
			window.Gateway = "team-a/ingress"
			probe(403) // denied second route
			window.Routes = []string{"team-a/chat"}
			gatewayRead = false
			probe(403)
			gatewayRead = true
			window.Gateway = "team-b/ingress"
			probe(403)
			window.Gateway = "team-a/ingress"
			check(t, json.Unmarshal(probe(200).Body.Bytes(), &result))
			require.Equal(t, 2, result["total"].Requests)
			require.Equal(t, 2, result["team-a/chat"].Requests)
			window.Gateway = ""
			window.Routes = []string{"team-a/other"}
			probe(403)
			a.Identity.fine = false
			window.Gateway = "team-a/ingress"
			window.Routes = []string{"team-a/chat", "team-a/other"}
			check(t, json.Unmarshal(probe(200).Body.Bytes(), &result))
			total := result["total"]
			require.Equal(t, 3, total.Requests)
			require.Equal(t, 5.0, total.MedianMs)
			require.Equal(t, 27.0, total.P95Ms)
			require.Len(t, total.Series, 2)
			require.Equal(t, 27.0, total.Series[0].P95Ms)
			require.Equal(t, 5.0, total.Series[1].P95Ms)
			require.Greater(t, total.Series[1].At-total.Series[0].At, int64(1500000))
			require.Equal(t, 5.0, result["team-a/chat"].P95Ms)
			require.Equal(t, 27.0, result["team-a/other"].P95Ms)
			window.Gateway = "team-a/missing"
			require.JSONEq(t, `{}`, probe(200).Body.String())
			window.Routes = []string{"team-b/chat"}
			probe(403)
			window.From = window.To.Add(-31 * 24 * time.Hour)
			probe(400)
		})
	}
}
