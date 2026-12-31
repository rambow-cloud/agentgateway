package enterprise

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	kjson "sigs.k8s.io/json"
)

type dashboardAnalyticsRequest struct {
	TimeRange struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"timeRange"`
	BucketSeconds int `json:"bucketSeconds"`
}

type spendRequest struct {
	TimeRange struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"timeRange"`
	BucketSeconds int    `json:"bucketSeconds"`
	GroupBy       string `json:"groupBy"`
	AttributeKey  string `json:"attributeKey,omitempty"`
	Filters       struct {
		Provider   []string            `json:"provider"`
		Model      []string            `json:"model"`
		User       []string            `json:"user"`
		VirtualKey []string            `json:"virtualKey"`
		Route      []string            `json:"route"`
		Namespace  []string            `json:"namespace"`
		Attributes map[string][]string `json:"attributes"`
	} `json:"filters"`
	Currency string `json:"currency,omitempty"`
}

type spendGroupRow struct {
	Key              string  `json:"key"`
	SpendUsd         float64 `json:"spendUsd"`
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	UnpricedRequests uint64  `json:"unpricedRequests"`
	InputTokens      uint64  `json:"inputTokens"`
	OutputTokens     uint64  `json:"outputTokens"`
	CacheReadTokens  uint64  `json:"cacheReadTokens"`
	CacheWriteTokens uint64  `json:"cacheWriteTokens"`
	TotalTokens      uint64  `json:"totalTokens"`
}

type spendSeriesBucket struct {
	Start    string             `json:"start"`
	TotalUsd float64            `json:"totalUsd"`
	Requests uint64             `json:"requests"`
	ByGroup  map[string]float64 `json:"byGroup"`
}

type spendResponse struct {
	TimeRange struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"timeRange"`
	BucketSeconds    int                 `json:"bucketSeconds"`
	GroupBy          string              `json:"groupBy"`
	Currency         string              `json:"currency"`
	CostSource       string              `json:"costSource"`
	UpdatedAt        string              `json:"updatedAt"`
	TotalSpendUsd    float64             `json:"totalSpendUsd"`
	TotalRequests    uint64              `json:"totalRequests"`
	TotalTokens      uint64              `json:"totalTokens"`
	UnpricedRequests uint64              `json:"unpricedRequests"`
	Groups           []spendGroupRow     `json:"groups"`
	Series           []spendSeriesBucket `json:"series"`
}

// dashboardSummary serves POST /api/logs/analytics/summary in Kubernetes mode,
// returning bucketed LLM/tool traffic, errors, token counts, and slow routes.
func (a API) dashboardSummary(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if !a.tracesEnabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, "Expected POST", http.StatusBadRequest)
		return
	}
	var req dashboardAnalyticsRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	problems, decode := kjson.UnmarshalStrict(body, &req)
	if err != nil || decode != nil || len(problems) != 0 {
		http.Error(w, "Invalid analytics request", http.StatusBadRequest)
		return
	}
	from, to, bucketSec, err := normalizeTimeWindow(req.TimeRange.From, req.TimeRange.To, req.BucketSeconds)
	if err != nil {
		http.Error(w, "Invalid time range", http.StatusBadRequest)
		return
	}

	resp, err := a.queryDashboardSummary(ctx, from, to, bucketSec)
	if err != nil {
		http.Error(w, "Trace storage unavailable", http.StatusServiceUnavailable)
		return
	}
	respond(w, resp)
}

func normalizeTimeWindow(from, to time.Time, bucketSeconds int) (time.Time, time.Time, int, error) {
	if to.IsZero() {
		to = time.Now().UTC()
	}
	if from.IsZero() {
		from = to.Add(-24 * time.Hour)
	}
	const maxWindow = 30 * 24 * time.Hour
	if !from.Before(to) || to.Sub(from) > maxWindow || from.Year() < 1970 || to.Year() > 2261 {
		return time.Time{}, time.Time{}, 0, errTraceFilter
	}
	if bucketSeconds <= 0 {
		spanSec := int(to.Sub(from).Seconds())
		switch {
		case spanSec <= 6*3600:
			bucketSeconds = 300
		case spanSec <= 48*3600:
			bucketSeconds = 3600
		default:
			bucketSeconds = 86400
		}
	}
	if bucketSeconds < 60 {
		bucketSeconds = 60
	}
	if bucketSeconds > 86400 {
		bucketSeconds = 86400
	}
	return from.UTC(), to.UTC(), bucketSeconds, nil
}

func (a API) queryDashboardSummary(ctx context.Context, from, to time.Time, bucketSec int) (fields, error) {
	stepMs := int64(bucketSec) * 1000
	args := []any{from.UnixMilli(), stepMs, from.UnixMilli(), to.UnixMilli(), a.Identity.cluster}
	nsFilter := ""
	if !slices.Contains(a.Identity.namespaces, "") {
		nsFilter = " AND " + traceField("resource", "k8s.namespace.name") + " IN (?)"
		args = append(args, a.Identity.namespaces)
	}
	query := `WITH toJSONString(ResourceAttributes) AS resource, toJSONString(SpanAttributes) AS attrs,
 toInt32OrNull(` + traceField("attrs", "http.response.status_code") + `) AS code,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.input_tokens") + `) AS inTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.output_tokens") + `) AS outTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.cache_read_input_tokens") + `) AS cacheReadTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.cache_creation_input_tokens") + `) AS cacheWriteTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.reasoning_tokens") + `) AS reasonTok,
 toFloat64OrNull(` + traceField("attrs", "gen_ai.usage.cost") + `) AS costUsd,
 (` + traceField("attrs", "gen_ai.tool.name") + ` != '' OR ` + traceField("attrs", "mcp.method.name") + ` = 'tools/call') AS isTool,
 (` + traceField("attrs", "gen_ai.operation.name") + ` != '' OR ` + traceField("attrs", "gen_ai.request.model") + ` != '') AS isLlm
 SELECT intDiv(toUnixTimestamp64Milli(Timestamp) - ?, ?) AS bucket,
  count() AS reqs,
  countIf(isLlm) AS llmReqs,
  countIf(isTool) AS toolCalls,
  countIf(code >= 400) AS errs,
  sum(inTok) AS inputTokens,
  sum(outTok) AS outputTokens,
  sum(cacheReadTok) AS cacheReadTokens,
  sum(cacheWriteTok) AS cacheWriteTokens,
  sum(reasonTok) AS reasoningTokens,
  sum(coalesce(costUsd, 0)) AS costTotal,
  countIf(isLlm AND costUsd IS NULL) AS unpriced,
  sum(Duration) / 1000000 AS durationMs
 FROM otel_traces_json
 WHERE Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp < fromUnixTimestamp64Milli(?)
  AND JSONExtractString(resource, 'cluster_name') = ?
  AND match(TraceId, '^[0-9a-f]{32}$') AND match(SpanId, '^[0-9a-f]{16}$')` + nsFilter + `
 GROUP BY bucket ORDER BY bucket
 SETTINGS max_execution_time=3`

	rows, err := a.Usage.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	buckets := []fields{}
	var totalToolCalls, totalLlmRequests uint64
	for rows.Next() {
		var bucket int64
		var reqs, llmReqs, toolCalls, errs, inTok, outTok, cacheRead, cacheWrite, reasonTok, unpriced uint64
		var costTotal, durationMs float64
		if err := rows.Scan(&bucket, &reqs, &llmReqs, &toolCalls, &errs, &inTok, &outTok, &cacheRead, &cacheWrite, &reasonTok, &costTotal, &unpriced, &durationMs); err != nil {
			return nil, err
		}
		if bucket < 0 {
			continue
		}
		totalToolCalls += toolCalls
		totalLlmRequests += llmReqs
		start := time.UnixMilli(from.UnixMilli() + bucket*stepMs).UTC().Format(time.RFC3339)
		buckets = append(buckets, fields{
			"start":            start,
			"group":            fields{},
			"requests":         reqs,
			"llmRequests":      llmReqs,
			"toolCalls":        toolCalls,
			"errors":           errs,
			"inputTokens":      inTok,
			"outputTokens":     outTok,
			"totalTokens":      inTok + outTok,
			"cacheReadTokens":  cacheRead,
			"cacheWriteTokens": cacheWrite,
			"reasoningTokens":  reasonTok,
			"cost":             sanitizeFloat(costTotal),
			"unpricedRequests": unpriced,
			"durationMs":       sanitizeFloat(durationMs),
			"ttftRequests":     uint64(0),
			"ttftMs":           float64(0),
			"maxTtftMs":        float64(0),
			"generationTokens": uint64(0),
			"generationMs":     float64(0),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	slowRoutes, err := a.querySlowRoutes(ctx, from, to)
	if err != nil {
		return nil, err
	}

	return fields{
		"timeRange":     fields{"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)},
		"bucketSeconds": bucketSec,
		"buckets":       buckets,
		"groups":        []fields{},
		"toolCalls":     totalToolCalls,
		"llmRequests":   totalLlmRequests,
		"slowRoutes":    slowRoutes,
		"updatedAt":     time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (a API) querySlowRoutes(ctx context.Context, from, to time.Time) ([]fields, error) {
	args := []any{from.UnixMilli(), to.UnixMilli(), a.Identity.cluster}
	nsFilter := ""
	if !slices.Contains(a.Identity.namespaces, "") {
		nsFilter = " AND " + traceField("resource", "k8s.namespace.name") + " IN (?)"
		args = append(args, a.Identity.namespaces)
	}
	query := `WITH toJSONString(ResourceAttributes) AS resource, toJSONString(SpanAttributes) AS attrs,
 coalesce(nullIf(` + traceField("attrs", "route") + `,''),` + traceField("attrs", "agw.route") + `) AS routeKey,
 toInt32OrNull(` + traceField("attrs", "http.response.status_code") + `) AS code
 SELECT routeKey, count() AS reqs, countIf(code >= 400) AS errs,
  quantileTDigest(0.95)(Duration) / 1000000 AS p95Ms
 FROM otel_traces_json
 WHERE Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp < fromUnixTimestamp64Milli(?)
  AND JSONExtractString(resource, 'cluster_name') = ?
  AND routeKey != ''` + nsFilter + `
 GROUP BY routeKey
 ORDER BY p95Ms DESC, reqs DESC
 LIMIT 5
 SETTINGS max_execution_time=3`

	rows, err := a.Usage.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []fields{}
	for rows.Next() {
		var route string
		var reqs, errs uint64
		var p95 float64
		if err := rows.Scan(&route, &reqs, &errs, &p95); err != nil {
			return nil, err
		}
		result = append(result, fields{
			"route":    route,
			"requests": reqs,
			"errors":   errs,
			"p95Ms":    sanitizeFloat(p95),
		})
	}
	return result, rows.Err()
}

// spend handles POST /api/costs/spend and POST /api/costs/spend/export.
func (a API) spend(ctx context.Context, w http.ResponseWriter, r *http.Request, exportCSV bool) {
	if !a.CostManagement || !a.tracesEnabled() {
		http.Error(w, "Spend analytics unavailable", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, "Expected POST", http.StatusBadRequest)
		return
	}
	var req spendRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	problems, decode := kjson.UnmarshalStrict(body, &req)
	if err != nil || decode != nil || len(problems) != 0 {
		http.Error(w, "Invalid spend request", http.StatusBadRequest)
		return
	}
	resp, err := a.querySpend(ctx, req)
	switch {
	case errors.Is(err, errTraceFilter):
		http.Error(w, "Invalid spend filter", http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, "Trace storage unavailable", http.StatusServiceUnavailable)
		return
	}
	if !exportCSV {
		respond(w, resp)
		return
	}
	rawCSV, err := renderSpendCSV(resp)
	if err != nil {
		http.Error(w, "Failed to generate CSV", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="spend-export.csv"`)
	_, _ = w.Write(rawCSV)
}

func (a API) spendDimensionExpr(groupBy, attrKey string) (string, string, error) {
	switch groupBy {
	case "", "provider":
		return traceField("attrs", "gen_ai.provider.name"), "provider", nil
	case "model":
		return "coalesce(nullIf(" + traceField("attrs", "gen_ai.response.model") + ",'')," + traceField("attrs", "gen_ai.request.model") + ")", "model", nil
	case "user":
		return "coalesce(nullIf(" + traceField("attrs", "agentgateway.user") + ",'')," + traceField("attrs", "gen_ai.request.user") + ")", "user", nil
	case "virtualKey":
		return traceField("attrs", "agentgateway.virtual_key"), "virtualKey", nil
	case "route":
		return "coalesce(nullIf(" + traceField("attrs", "route") + ",'')," + traceField("attrs", "agw.route") + ")", "route", nil
	case "namespace":
		return traceField("resource", "k8s.namespace.name"), "namespace", nil
	case "attribute":
		if !a.Identity.traceMetadata[attrKey] {
			return "", "", errTraceFilter
		}
		return traceField("attrs", attrKey), "attribute:" + attrKey, nil
	default:
		return "", "", errTraceFilter
	}
}

func (a API) querySpend(ctx context.Context, req spendRequest) (spendResponse, error) {
	from, to, bucketSec, err := normalizeTimeWindow(req.TimeRange.From, req.TimeRange.To, req.BucketSeconds)
	if err != nil {
		return spendResponse{}, err
	}
	dimExpr, groupLabel, err := a.spendDimensionExpr(req.GroupBy, req.AttributeKey)
	if err != nil {
		return spendResponse{}, err
	}

	stepMs := int64(bucketSec) * 1000
	args := []any{from.UnixMilli(), stepMs, from.UnixMilli(), to.UnixMilli(), a.Identity.cluster}
	where := `WHERE Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp < fromUnixTimestamp64Milli(?)
  AND JSONExtractString(resource, 'cluster_name') = ?
  AND match(TraceId, '^[0-9a-f]{32}$') AND match(SpanId, '^[0-9a-f]{16}$')`

	if !slices.Contains(a.Identity.namespaces, "") {
		where += " AND " + traceField("resource", "k8s.namespace.name") + " IN (?)"
		args = append(args, a.Identity.namespaces)
	}
	addFilter := func(expr string, values []string) error {
		if len(values) == 0 {
			return nil
		}
		if len(values) > 50 {
			return errTraceFilter
		}
		for _, v := range values {
			if len(v) > 256 {
				return errTraceFilter
			}
		}
		where += " AND " + expr + " IN (?)"
		args = append(args, values)
		return nil
	}
	if err := addFilter(traceField("attrs", "gen_ai.provider.name"), req.Filters.Provider); err != nil {
		return spendResponse{}, err
	}
	if err := addFilter("coalesce(nullIf("+traceField("attrs", "gen_ai.response.model")+",''),"+traceField("attrs", "gen_ai.request.model")+")", req.Filters.Model); err != nil {
		return spendResponse{}, err
	}
	if err := addFilter("coalesce(nullIf("+traceField("attrs", "agentgateway.user")+",''),"+traceField("attrs", "gen_ai.request.user")+")", req.Filters.User); err != nil {
		return spendResponse{}, err
	}
	if err := addFilter(traceField("attrs", "agentgateway.virtual_key"), req.Filters.VirtualKey); err != nil {
		return spendResponse{}, err
	}
	if err := addFilter("coalesce(nullIf("+traceField("attrs", "route")+",''),"+traceField("attrs", "agw.route")+")", req.Filters.Route); err != nil {
		return spendResponse{}, err
	}
	if err := addFilter(traceField("resource", "k8s.namespace.name"), req.Filters.Namespace); err != nil {
		return spendResponse{}, err
	}
	for attr, values := range req.Filters.Attributes {
		if !a.Identity.traceMetadata[attr] {
			return spendResponse{}, errTraceFilter
		}
		if err := addFilter(traceField("attrs", attr), values); err != nil {
			return spendResponse{}, err
		}
	}

	query := `WITH toJSONString(ResourceAttributes) AS resource, toJSONString(SpanAttributes) AS attrs,
 if(empty(` + dimExpr + `), '(unattributed)', ` + dimExpr + `) AS dimKey,
 toInt32OrNull(` + traceField("attrs", "http.response.status_code") + `) AS code,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.input_tokens") + `) AS inTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.output_tokens") + `) AS outTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.cache_read_input_tokens") + `) AS cacheReadTok,
 toUInt64OrZero(` + traceField("attrs", "gen_ai.usage.cache_creation_input_tokens") + `) AS cacheWriteTok,
 toFloat64OrNull(` + traceField("attrs", "gen_ai.usage.cost") + `) AS costUsd
 SELECT dimKey,
  intDiv(toUnixTimestamp64Milli(Timestamp) - ?, ?) AS bucket,
  sum(coalesce(costUsd, 0)) AS spendUsd,
  count() AS reqs,
  countIf(code >= 400) AS errs,
  countIf(costUsd IS NULL) AS unpriced,
  sum(inTok) AS inputTokens,
  sum(outTok) AS outputTokens,
  sum(cacheReadTok) AS cacheReadTokens,
  sum(cacheWriteTok) AS cacheWriteTokens
 FROM otel_traces_json ` + where + `
 GROUP BY dimKey, bucket
 ORDER BY bucket ASC, spendUsd DESC
 LIMIT 2000
 SETTINGS max_execution_time=3`

	rows, err := a.Usage.QueryContext(ctx, query, args...)
	if err != nil {
		return spendResponse{}, err
	}
	defer rows.Close()

	groupTotals := map[string]*spendGroupRow{}
	bucketMap := map[int64]*spendSeriesBucket{}
	var resp spendResponse
	resp.TimeRange.From = from.Format(time.RFC3339)
	resp.TimeRange.To = to.Format(time.RFC3339)
	resp.BucketSeconds = bucketSec
	resp.GroupBy = groupLabel
	resp.Currency = "USD"
	resp.CostSource = "otel_spans"
	resp.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	for rows.Next() {
		var dim string
		var bucket int64
		var spend float64
		var reqs, errs, unpriced, inTok, outTok, cacheRead, cacheWrite uint64
		if err := rows.Scan(&dim, &bucket, &spend, &reqs, &errs, &unpriced, &inTok, &outTok, &cacheRead, &cacheWrite); err != nil {
			return spendResponse{}, err
		}
		spend = sanitizeFloat(spend)
		g := groupTotals[dim]
		if g == nil {
			g = &spendGroupRow{Key: dim}
			groupTotals[dim] = g
		}
		g.SpendUsd += spend
		g.Requests += reqs
		g.Errors += errs
		g.UnpricedRequests += unpriced
		g.InputTokens += inTok
		g.OutputTokens += outTok
		g.CacheReadTokens += cacheRead
		g.CacheWriteTokens += cacheWrite
		g.TotalTokens += inTok + outTok

		resp.TotalSpendUsd += spend
		resp.TotalRequests += reqs
		resp.TotalTokens += inTok + outTok
		resp.UnpricedRequests += unpriced

		if bucket >= 0 {
			b := bucketMap[bucket]
			if b == nil {
				b = &spendSeriesBucket{
					Start:   time.UnixMilli(from.UnixMilli() + bucket*stepMs).UTC().Format(time.RFC3339),
					ByGroup: map[string]float64{},
				}
				bucketMap[bucket] = b
			}
			b.TotalUsd += spend
			b.Requests += reqs
			b.ByGroup[dim] += spend
		}
	}
	if err := rows.Err(); err != nil {
		return spendResponse{}, err
	}

	resp.Groups = make([]spendGroupRow, 0, len(groupTotals))
	for _, g := range groupTotals {
		resp.Groups = append(resp.Groups, *g)
	}
	sort.Slice(resp.Groups, func(i, j int) bool {
		if resp.Groups[i].SpendUsd != resp.Groups[j].SpendUsd {
			return resp.Groups[i].SpendUsd > resp.Groups[j].SpendUsd
		}
		return resp.Groups[i].Key < resp.Groups[j].Key
	})

	bucketKeys := make([]int64, 0, len(bucketMap))
	for k := range bucketMap {
		bucketKeys = append(bucketKeys, k)
	}
	slices.Sort(bucketKeys)
	resp.Series = make([]spendSeriesBucket, 0, len(bucketKeys))
	for _, k := range bucketKeys {
		resp.Series = append(resp.Series, *bucketMap[k])
	}
	return resp, nil
}

func sanitizeFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// csvSafeCell neutralizes spreadsheet formula injection while preserving plain data.
func csvSafeCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 0 {
		switch s[0] {
		case '=', '+', '-', '@', '\t':
			return "'" + s
		}
	}
	return s
}

func renderSpendCSV(resp spendResponse) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := []string{
		"group_by", "group_key", "currency", "from_utc", "to_utc", "bucket_seconds",
		"spend_usd", "requests", "errors", "unpriced_requests",
		"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "total_tokens",
	}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for _, g := range resp.Groups {
		row := []string{
			csvSafeCell(resp.GroupBy),
			csvSafeCell(g.Key),
			csvSafeCell(resp.Currency),
			resp.TimeRange.From,
			resp.TimeRange.To,
			strconv.Itoa(resp.BucketSeconds),
			fmt.Sprintf("%.6f", g.SpendUsd),
			strconv.FormatUint(g.Requests, 10),
			strconv.FormatUint(g.Errors, 10),
			strconv.FormatUint(g.UnpricedRequests, 10),
			strconv.FormatUint(g.InputTokens, 10),
			strconv.FormatUint(g.OutputTokens, 10),
			strconv.FormatUint(g.CacheReadTokens, 10),
			strconv.FormatUint(g.CacheWriteTokens, 10),
			strconv.FormatUint(g.TotalTokens, 10),
		}
		if err := w.Write(row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
