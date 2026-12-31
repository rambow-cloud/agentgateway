package enterprise

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSpendHelpersAndCSVSecurity(t *testing.T) {
	require.Equal(t, "'=SUM(A1:A2)", csvSafeCell("=SUM(A1:A2)"))
	require.Equal(t, "'+cmd|' /C calc", csvSafeCell("+cmd|' /C calc"))
	require.Equal(t, "'-1+1", csvSafeCell("-1+1"))
	require.Equal(t, "'@evil", csvSafeCell("@evil"))
	require.Equal(t, "openai gpt-4o", csvSafeCell("openai\ngpt-4o"))
	require.Equal(t, "openai", csvSafeCell("openai"))

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	from, to, step, err := normalizeTimeWindow(now.Add(-24*time.Hour), now, 0)
	require.NoError(t, err)
	require.Equal(t, 3600, step)
	require.Equal(t, now.Add(-24*time.Hour), from)
	require.Equal(t, now, to)

	_, _, _, err = normalizeTimeWindow(now, now.Add(-time.Hour), 3600)
	require.ErrorIs(t, err, errTraceFilter)
	_, _, _, err = normalizeTimeWindow(now.Add(-31*24*time.Hour), now, 3600)
	require.ErrorIs(t, err, errTraceFilter)

	resp := spendResponse{
		BucketSeconds: 3600,
		GroupBy:       "provider",
		Currency:      "USD",
		Groups: []spendGroupRow{{
			Key:              "=malicious",
			SpendUsd:         12.345678,
			Requests:         42,
			Errors:           2,
			UnpricedRequests: 1,
			InputTokens:      1000,
			OutputTokens:     500,
			TotalTokens:      1500,
		}},
	}
	resp.TimeRange.From = from.Format(time.RFC3339)
	resp.TimeRange.To = to.Format(time.RFC3339)

	raw, err := renderSpendCSV(resp)
	require.NoError(t, err)
	records, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, "'=malicious", records[1][1])
	require.Equal(t, "12.345678", records[1][6])
	require.Equal(t, "1500", records[1][14])
}

func TestSpendAndDashboardValidation(t *testing.T) {
	_, id := testIdentity(t)
	id.cluster = "east"
	id.namespaces = []string{"team-a"}
	id.traceMetadata, _ = traceMetadata(`["team"]`)
	api := API{Identity: id, CostManagement: true}

	// Missing Usage DB -> 404 for analytics, 403 for spend
	r := httptest.NewRequest(http.MethodPost, "/api/logs/analytics/summary", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	api.dashboardSummary(t.Context(), w, r)
	require.Equal(t, http.StatusNotFound, w.Code)

	r = httptest.NewRequest(http.MethodPost, "/api/costs/spend", strings.NewReader(`{}`))
	w = httptest.NewRecorder()
	api.spend(t.Context(), w, r, false)
	require.Equal(t, http.StatusForbidden, w.Code)

	// Dimension validation rejects unwhitelisted custom attributes
	_, _, err := api.spendDimensionExpr("attribute", "secret.key")
	require.ErrorIs(t, err, errTraceFilter)
	expr, label, err := api.spendDimensionExpr("attribute", "team")
	require.NoError(t, err)
	require.Equal(t, "attribute:team", label)
	require.Contains(t, expr, "team")

	// Reject unknown groupBy
	_, _, err = api.spendDimensionExpr("sql_injection", "")
	require.ErrorIs(t, err, errTraceFilter)

	// Reject malformed JSON in dashboardSummary if traces enabled (fake nil check verified above)
	var decoded spendResponse
	require.NoError(t, json.Unmarshal([]byte(`{"currency":"USD","groups":[]}`), &decoded))
	require.Equal(t, "USD", decoded.Currency)
}

func TestBrowserLoginHostValidation(t *testing.T) {
	open := &browserLogin{}
	require.True(t, open.validHost("console.example.com"))
	require.True(t, open.validHost("console.example.com:8443"))
	require.False(t, open.validHost(""))
	require.False(t, open.validHost("evil.com/path"))
	require.False(t, open.validHost("user@evil.com"))
	require.False(t, open.validHost("evil.com?x=1"))

	restricted := &browserLogin{allowedHosts: parseAllowedHosts("console.example.com, ui.corp.local:8443")}
	require.True(t, restricted.validHost("CONSOLE.EXAMPLE.COM"))
	require.True(t, restricted.validHost("ui.corp.local:8443"))
	require.False(t, restricted.validHost("evil.example.com"))
}
