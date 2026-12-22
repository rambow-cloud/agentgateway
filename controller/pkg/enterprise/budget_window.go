package enterprise

import (
	"net/http"
	"regexp"
	"time"
)

// Match EnterpriseAgentgatewayBudget.window, including a well-formed but
// unknown IANA name. Keep the requested spelling in the draft.
var zoneName = regexp.MustCompile(`^(UTC|[A-Za-z_]+/[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)?)$`)

func (a *API) previewBudgetWindow(w http.ResponseWriter, r *http.Request) {
	if a.Identity == nil || !a.CostManagement || a.caller.user == "" {
		http.Error(w, "Resource unavailable", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	for key, values := range q {
		if len(values) != 1 || values[0] == "" || (key != "unit" && key != "alignment" && key != "timeZone") {
			http.Error(w, "Invalid budget window", http.StatusBadRequest)
			return
		}
	}
	result := budgetWindow(time.Now(), q.Get("unit"), q.Get("alignment"), q.Get("timeZone"))
	if result == nil {
		http.Error(w, "Invalid budget window", http.StatusBadRequest)
		return
	}
	respond(w, result)
}

func budgetWindow(now time.Time, unit, alignment, zone string) fields {
	days := map[string]int64{"Day": 1, "Week": 7, "Month": 30, "Year": 365}[unit]
	if days == 0 {
		return nil
	}
	if alignment == "" || alignment == "Fixed" {
		if zone != "" {
			return nil
		}
		duration := days * 86400000
		start := now.UnixMilli() / duration * duration
		return fields{"start": start, "end": start + duration, "timeZone": "UTC"}
	}
	if alignment != "Calendar" || (unit != "Month" && unit != "Year") {
		return nil
	}
	if zone == "" {
		zone = "UTC"
	}
	if len(zone) > 64 || !zoneName.MatchString(zone) {
		return nil
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		loc = time.UTC
	}
	y, m, _ := now.In(loc).Date()
	step := time.Month(1)
	if unit == "Year" {
		m = time.January
		step = 12
	}
	// Some zones skip or repeat local midnight. Use the first instant of the
	// new month, regardless of the offset on the previous day.
	first := func(month time.Month) int64 {
		date := time.Date(y, month, 1, 0, 0, 0, 0, time.UTC)
		lo, hi := date.Add(-24*time.Hour).Unix(), date.Add(24*time.Hour).Unix()
		for lo+1 < hi {
			mid := (lo + hi) / 2
			local := time.Unix(mid, 0).In(loc)
			if local.Year() == date.Year() && local.Month() == date.Month() {
				hi = mid
			} else {
				lo = mid
			}
		}
		return hi * 1000
	}
	return fields{"start": first(m), "end": first(m + step), "timeZone": loc.String()}
}
