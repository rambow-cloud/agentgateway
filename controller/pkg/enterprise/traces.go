package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	kjson "sigs.k8s.io/json"
)

type traceSearch struct {
	Query     string `json:"query"`
	TimeRange struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"timeRange"`
	Limit             int  `json:"limit"`
	IncludeAttributes bool `json:"includeAttributes"`
	Filters           struct {
		HTTPStatus    []int               `json:"httpStatus"`
		Provider      []string            `json:"provider"`
		RequestModel  []string            `json:"requestModel"`
		ResponseModel []string            `json:"responseModel"`
		Attributes    map[string][]string `json:"attributes"`
		TraceID       string              `json:"traceId"`
	} `json:"filters"`
}

type traceDetail struct {
	ID             string `json:"id"`
	IncludePayload bool   `json:"includePayload"`
}

var traceKey = regexp.MustCompile(`^([0-9a-f]{32})(?:\.([0-9a-f]{16}))?$`)

func (a API) tracesEnabled() bool {
	return a.Identity != nil && a.Identity.cluster != "" && len(a.Identity.namespaces) > 0 && a.caller.user != "" && a.Usage != nil
}

func (a API) traces(ctx context.Context, w http.ResponseWriter, r *http.Request, detail bool) {
	if !a.tracesEnabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, "Expected POST", 400)
		return
	}
	var search traceSearch
	var get traceDetail
	var target any = &search
	if detail {
		target = &get
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	problems, decode := kjson.UnmarshalStrict(body, target)
	if err != nil || decode != nil || len(problems) != 0 || strings.TrimSpace(string(body)) == "null" || (detail && get.ID == "") || search.Limit < 0 || search.Limit > 100 {
		http.Error(w, "Invalid trace request", 400)
		return
	}
	payload := a.canReadTracePayloads()
	logs, err := a.traceRows(ctx, search, get, payload)
	switch {
	case errors.Is(err, errTraceFilter):
		http.Error(w, "Invalid trace filter", 400)
	case err != nil:
		http.Error(w, "Trace storage unavailable", 503)
	case !detail:
		respond(w, fields{"logs": logs})
	case len(logs) == 0:
		respond(w, fields{"log": nil})
	default:
		respond(w, fields{"log": logs[0]})
	}
}

var errTraceFilter = errors.New("invalid trace filter")

// Only called with fixed column names and attribute paths from the server.
// Both Map (dotted keys) and native JSON (nested keys) are used by OTLP.
func traceField(column, path string) string {
	keys := "'" + strings.ReplaceAll(path, ".", "','") + "'"
	scalar := func(k string) string {
		args := column + "," + k
		return "if(JSONType(" + args + ") IN ('Object','Array'),'',JSONExtract(" + args + ",'String'))"
	}
	return "coalesce(nullIf(" + scalar("'"+path+"'") + ",'')," + scalar(keys) + ")"
}

func (a API) traceRows(ctx context.Context, search traceSearch, get traceDetail, payload bool) ([]fields, error) {
	query := `WITH toJSONString(ResourceAttributes) AS resource, toJSONString(SpanAttributes) AS attrs
SELECT Timestamp,TraceId,SpanId,ParentSpanId,Duration,resource,attrs FROM otel_traces_json
WHERE match(TraceId,'^[0-9a-f]{32}$') AND match(SpanId,'^[0-9a-f]{16}$')
 AND JSONExtractString(resource,'cluster_name')=?`
	from, to := search.TimeRange.From, search.TimeRange.To
	if to.IsZero() {
		to = time.Now().UTC()
	}
	const window = 30 * 24 * time.Hour
	if from.IsZero() {
		from = to.Add(-window)
	}
	if !from.Before(to) || to.Sub(from) > window || from.Year() < 1970 || to.Year() > 2261 || len(search.Query) > 256 {
		return nil, errTraceFilter
	}
	args := []any{a.Identity.cluster}
	// A deep link may refer to a historical search. Do not apply the
	// default recent window to exact-ID reads.
	if (get.ID == "" && search.Filters.TraceID == "") || !search.TimeRange.From.IsZero() || !search.TimeRange.To.IsZero() {
		query += " AND Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp < fromUnixTimestamp64Milli(?)"
		args = append(args, from.UnixMilli(), to.UnixMilli())
	}
	if search.Query != "" {
		// Never search arbitrary attributes. A match count can disclose
		// a value even when its presentation is redacted.
		parts := []string{"TraceId", "SpanId"}
		for _, path := range []string{"http.request.method", "url.path", "gen_ai.operation.name", "gen_ai.request.model", "route", "mcp.method.name", "agentgateway.user"} {
			parts = append(parts, traceField("attrs", path))
		}
		query += " AND positionCaseInsensitiveUTF8(concat(" + strings.Join(parts, ", ' ',") + "),?)>0"
		args = append(args, search.Query)
	}
	if !slices.Contains(a.Identity.namespaces, "") {
		query += " AND " + traceField("resource", "k8s.namespace.name") + " IN (?)"
		args = append(args, a.Identity.namespaces)
	}
	f := search.Filters
	key := f.TraceID
	limit := search.Limit
	if limit == 0 {
		limit = 100
	}
	if get.ID != "" {
		key = get.ID
		limit = 1
	}
	if key != "" {
		parts := traceKey.FindStringSubmatch(key)
		if parts == nil {
			return nil, errTraceFilter
		}
		query += " AND TraceId=?"
		args = append(args, parts[1])
		if parts[2] != "" {
			query += " AND SpanId=?"
			args = append(args, parts[2])
		}
	}
	if len(f.HTTPStatus) > 0 {
		query += " AND toInt32OrNull(" + traceField("attrs", "http.response.status_code") + ") IN (?)"
		args = append(args, f.HTTPStatus)
	}
	filter := func(path string, values []string) {
		if len(values) > 0 {
			query += " AND " + traceField("attrs", path) + " IN (?)"
			args = append(args, values)
		}
	}
	filter("gen_ai.provider.name", f.Provider)
	filter("gen_ai.request.model", f.RequestModel)
	filter("gen_ai.response.model", f.ResponseModel)
	for k, v := range f.Attributes {
		switch k {
		case "agentgateway.user", "agentgateway.group", "agw.api_key.name", "user_agent.name":
			if !payload && !a.Identity.traceMetadata[k] {
				return nil, errTraceFilter
			}
			filter(k, v)
		default:
			return nil, errTraceFilter
		}
	}
	query += ` ORDER BY Timestamp DESC,TraceId,SpanId LIMIT ?
SETTINGS max_execution_time=3,max_result_bytes=8388608,result_overflow_mode='throw'`
	rows, err := a.Usage.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	logs := []fields{}
	for rows.Next() {
		var ts time.Time
		var trace, span, parent, resource, attrs string
		var elapsed uint64
		if err := rows.Scan(&ts, &trace, &span, &parent, &elapsed, &resource, &attrs); err != nil {
			return nil, err
		}
		projected := fields{}
		for i, raw := range []string{resource, attrs} {
			var data fields
			decoder := json.NewDecoder(strings.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&data); err != nil {
				return nil, err
			}
			for name, value := range traceAttributes(data, a.Identity.traceMetadata, payload) {
				if i == 1 {
					if _, exists := projected[name]; exists {
						continue
					}
				}
				projected[name] = value
			}
		}
		projected["cluster_name"] = a.Identity.cluster
		duration := time.Duration(min(elapsed, uint64(math.MaxInt64)))
		log := traceLog(trace, span, ts, duration, projected, search.IncludeAttributes || get.IncludePayload)
		if len(parent) == 16 && traceKey.MatchString(trace+"."+parent) {
			log["parentSpanId"] = parent
		}
		logs = append(logs, log)
	}
	return logs, rows.Err()
}

// Derive every display field from the authorized projection, including
// previews, instead of copying the full span or its free-form status message.
func traceLog(trace, span string, ts time.Time, duration time.Duration, attrs fields, include bool) fields {
	number := func(name string) any {
		switch v := attrs[name].(type) {
		case json.Number:
			return v
		case string:
			if n, err := strconv.ParseFloat(v, 64); err == nil && json.Valid([]byte(v)) {
				return n
			}
		}
		return nil
	}
	log := fields{
		"id": trace + "." + span, "traceId": trace, "spanId": span,
		"startedAt": ts.UTC(), "completedAt": ts.Add(duration).UTC(),
		"durationMs": float64(duration) / float64(time.Millisecond),
		"httpStatus": number("http.response.status_code"),
		"genAi": fields{
			"operationName": value(attrs, "gen_ai.operation.name"),
			"providerName":  value(attrs, "gen_ai.provider.name"),
			"requestModel":  value(attrs, "gen_ai.request.model"),
			"responseModel": value(attrs, "gen_ai.response.model"),
		},
		"usage": fields{
			"inputTokens":  number("gen_ai.usage.input_tokens"),
			"outputTokens": number("gen_ai.usage.output_tokens"),
			"totalTokens":  number("gen_ai.usage.total_tokens"),
		},
		"cost":       number("agw.ai.usage.cost.total"),
		"hasPayload": attrs["gen_ai.prompt"] != nil || attrs["gen_ai.completion"] != nil,
	}
	if include {
		log["attributes"] = attrs
	}
	return log
}
