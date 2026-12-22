package enterprise

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"time"

	"github.com/shopspring/decimal"
)

// Match KubernetesWindow.id in the proxy. Bind the lookup to the full CRD
// identity and subject pattern, without interpolating user data into SQL.
func entryID(namespace, resource string, entry fields) string {
	encode := func(v any) string {
		raw, _ := json.Marshal(v, json.Deterministic(true))
		return string(raw)
	}
	subject, _ := entry["subject"].(fields)
	if subject == nil {
		subject = fields{}
	}
	name := namespace + "/" + resource + "/" + value(entry, "name")
	scope := encode([]any{name, subject})
	unit := value(entry, "window", "unit")
	kind := map[string]int{"Day": 1, "Week": 7, "Month": 30, "Year": 365}[unit] * 86400
	zone := ""
	if value(entry, "window", "alignment") == "Calendar" {
		kind = 0
		if unit == "Year" {
			kind = 1
		}
		zone = value(entry, "window", "timeZone")
		if zone == "" {
			zone = "UTC"
		}
	}
	key := encode([]any{scope, value(entry, "limit", "unit"), kind, zone})
	digest := sha256.Sum256([]byte(key))
	return "kubernetes:" + hex.EncodeToString(digest[:])
}

// Collector retries can deliver a batch twice. Sum distinct events for each
// resolved subject, then show the most used individual allowance for a wildcard.
// Both Map and native JSON OTLP attributes are accepted.
const budgetUsageSQL = `
SELECT entry, winStart, winEnd, toString(max(total)), count(), max(observed)
FROM (
 SELECT entry, winStart, winEnd, scope, sum(amount) AS total, max(lastEvent) AS observed
 FROM (
  SELECT JSONExtractString(charge,'entry') AS entry, JSONExtractString(charge,'scope') AS scope,
   JSONExtractInt(charge,'start') AS winStart, JSONExtractInt(charge,'end') AS winEnd,
   JSONExtractString(charge,'event') AS event,
   max(toUnixTimestamp64Milli(Timestamp)) AS lastEvent, max(toDecimal256OrNull(JSONExtractString(charge,'amount'),28)) AS amount
  FROM (
   SELECT Timestamp, arrayJoin(JSONExtractArrayRaw(if(empty(JSONExtractString(attrs,'agw.ai.budgets.charges')),
    JSONExtractString(attrs,'agw','ai','budgets','charges'),JSONExtractString(attrs,'agw.ai.budgets.charges')))) AS charge
   FROM (
    SELECT Timestamp, toJSONString(LogAttributes) AS attrs FROM otel_logs_json
    WHERE Timestamp >= fromUnixTimestamp64Milli(?) AND Timestamp <= now64(3)
      AND JSONExtractString(toJSONString(ResourceAttributes),'cluster_name') = ?
   )
  )
  WHERE entry IN (?) AND event!='' AND scope!=''
  GROUP BY entry, winStart, winEnd, scope, event
  HAVING amount >= 0
 )
 GROUP BY entry, winStart, winEnd, scope
)
GROUP BY entry, winStart, winEnd
SETTINGS max_execution_time=3, max_result_rows=10000, result_overflow_mode='throw'`

type usageTarget struct {
	row, entry, window fields
}

func addBudgetUsage(ctx context.Context, db *sql.DB, cluster string, rows []fields, now time.Time) error {
	targets := map[string]usageTarget{}
	var ids []string
	since := now.UnixMilli()
	for _, row := range rows {
		if row["partial"] != false || row["enforced"] != "True" {
			continue
		}
		for _, entry := range row["value"].(fields)["budgets"].([]fields) {
			window := budgetWindow(now, value(entry, "window", "unit"), value(entry, "window", "alignment"), value(entry, "window", "timeZone"))
			if window == nil {
				continue
			}
			id := entryID(value(row, "namespace"), value(row, "id"), entry)
			targets[id] = usageTarget{row, entry, window}
			ids = append(ids, id)
			since = min(since, window["start"].(int64))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	result, err := db.QueryContext(ctx, budgetUsageSQL, since, cluster, ids)
	if err != nil {
		return err
	}
	defer result.Close()
	pending := map[string]fields{}
	for result.Next() {
		var id, total string
		var start, end, observed int64
		var subjects uint64
		if err := result.Scan(&id, &start, &end, &total, &subjects, &observed); err != nil {
			return err
		}
		target, ok := targets[id]
		if !ok || target.window["start"] != start || target.window["end"] != end {
			continue
		}
		limit := target.entry["limit"].(fields)
		ceiling, ok := limit["amount"].(int64)
		if !ok || ceiling <= 0 {
			continue
		}
		amount := decimal.NewFromInt(ceiling)
		used, err := decimal.NewFromString(total)
		if err != nil {
			return err
		}
		pending[id] = fields{"used": used.String(), "remaining": decimal.Max(decimal.Zero, amount.Sub(used)).String(), "exceeded": used.GreaterThanOrEqual(amount), "observed": observed, "subjects": subjects, "start": start, "end": end}
	}
	if err := result.Err(); err != nil {
		return err
	}
	for id, usage := range pending {
		target := targets[id]
		if target.row["entryUsage"] == nil {
			target.row["entryUsage"] = fields{}
		}
		target.row["entryUsage"].(fields)[value(target.entry, "name")] = usage
	}
	return nil
}
