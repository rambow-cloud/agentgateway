package enterprise

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
)

type routeWindow struct {
	Routes []string  `json:"routes"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
}

func (a API) routeStats(ctx context.Context, w http.ResponseWriter, r *http.Request, allowed permissionCheck) {
	if !a.tracesEnabled() || !allowed("traffic.route", "list", "") || !allowed("llm.provider", "list", "") {
		http.Error(w, "Route statistics unavailable", 403)
		return
	}
	var window routeWindow
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	problems, decode := kjson.UnmarshalStrict(data, &window)
	if err != nil || decode != nil || len(problems) != 0 || len(window.Routes) == 0 || len(window.Routes) > 200 || window.From.Year() < 1970 || window.To.Year() > 2261 || !window.From.Before(window.To) || window.To.Sub(window.From) > 30*24*time.Hour {
		http.Error(w, "Invalid route window", 400)
		return
	}
	scope := visibility{namespaces: a.Identity.namespaces}
	for _, key := range window.Routes {
		ns, name, _ := strings.Cut(key, "/")
		if len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || !scope.visible(ns) || a.Identity.fine && !allowed("traffic.route", "get", key) {
			http.Error(w, "Route statistics unavailable", 403)
			return
		}
	}
	stats, err := a.traceStats(ctx, window)
	if err != nil {
		http.Error(w, "Trace storage unavailable", 503)
		return
	}
	respond(w, stats)
}

// The proxy records namespace/name on request spans. Keep counts grouped by
// route: one route can split traffic across multiple backends.
func (a API) traceStats(ctx context.Context, window routeWindow) (map[string]fields, error) {
	query := `WITH toJSONString(ResourceAttributes) AS resource, toJSONString(SpanAttributes) AS attrs,
 coalesce(nullIf(` + traceField("attrs", "route") + `,''),` + traceField("attrs", "agw.route") + `) AS routeKey,
 toInt32OrNull(` + traceField("attrs", "http.response.status_code") + `) AS code
 SELECT routeKey,count(),countIf(code>=400),quantileTDigest(0.95)(Duration)/1000000
 FROM otel_traces_json
 WHERE Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp < fromUnixTimestamp64Milli(?)
 AND JSONExtractString(resource,'cluster_name')=? AND routeKey IN (?)
 AND match(TraceId,'^[0-9a-f]{32}$') AND match(SpanId,'^[0-9a-f]{16}$')
 AND code BETWEEN 100 AND 599 AND ` + traceField("attrs", "http.request.method") + `!=''`
	args := []any{window.From.UnixMilli(), window.To.UnixMilli(), a.Identity.cluster, window.Routes}
	if !slices.Contains(a.Identity.namespaces, "") {
		query += " AND " + traceField("resource", "k8s.namespace.name") + " IN (?)"
		args = append(args, a.Identity.namespaces)
	}
	rows, err := a.Usage.QueryContext(ctx, query+" GROUP BY routeKey SETTINGS max_execution_time=3", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := map[string]fields{}
	for rows.Next() {
		var key string
		var total, failed uint64
		var p95 float64
		if err := rows.Scan(&key, &total, &failed, &p95); err != nil {
			return nil, err
		}
		stats[key] = fields{"requests": total, "errors": failed, "p95Ms": p95}
	}
	return stats, rows.Err()
}
