package enterprise

import (
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestBudgetWindowPreview(t *testing.T) {
	at := func(text string) time.Time {
		v, err := time.Parse(time.RFC3339, text)
		require.NoError(t, err)
		return v
	}
	for _, tc := range []struct{ now, unit, alignment, zone, start, end string }{
		{"2026-12-22T11:39:00Z", "Week", "Fixed", "", "2026-12-17T00:00:00Z", "2026-12-24T00:00:00Z"},
		{"2026-12-22T11:39:00Z", "Month", "Calendar", "America/Los_Angeles", "2026-12-01T08:00:00Z", "2027-01-01T08:00:00Z"},
		{"2026-07-22T11:39:00Z", "Month", "Calendar", "America/Los_Angeles", "2026-07-01T07:00:00Z", "2026-08-01T07:00:00Z"},
		{"2024-02-29T12:00:00Z", "Month", "Calendar", "America/Nowhere", "2024-02-01T00:00:00Z", "2024-03-01T00:00:00Z"},
		{"2027-01-01T01:00:00Z", "Year", "Calendar", "America/Los_Angeles", "2026-01-01T08:00:00Z", "2027-01-01T08:00:00Z"},
	} {
		result := budgetWindow(at(tc.now), tc.unit, tc.alignment, tc.zone)
		require.Equal(t, at(tc.start).UnixMilli(), result["start"])
		require.Equal(t, at(tc.end).UnixMilli(), result["end"])
		require.Equal(t, result["end"], budgetWindow(at(tc.end), tc.unit, tc.alignment, tc.zone)["start"])
	}
	fixed := budgetWindow(time.Now(), "Month", "", "")
	require.Equal(t, int64(30*86400000), fixed["end"].(int64)-fixed["start"].(int64))
	require.Nil(t, budgetWindow(time.Now(), "Day", "Calendar", "UTC"))
	require.Nil(t, budgetWindow(time.Now(), "Month", "Fixed", "UTC"))
	require.Nil(t, budgetWindow(time.Now(), "Month", "Calendar", "PST"))
}
