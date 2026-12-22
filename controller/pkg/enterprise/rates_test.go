package enterprise

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type rateTransport func(*http.Request) (*http.Response, error)

func (f rateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReferenceRates(t *testing.T) {
	date := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	const sample = `<gesmes:Envelope xmlns:gesmes="urn:example"><Cube><Cube time="2026-10-09"><Cube currency="USD" rate="1.20"/><Cube currency="JPY" rate="142.200"/></Cube></Cube></gesmes:Envelope>`
	for _, bad := range []string{"", strings.Repeat("x", 65537), strings.Replace(sample, "USD", "ABC", 1), strings.Replace(sample, "JPY", "USD", 1), strings.Replace(sample, "10-09", "10-11", 1), strings.Replace(sample, "10-09", "09-20", 1), strings.Replace(sample, "1.20", "0.00", 1), strings.Replace(sample, "1.20", "1e9", 1)} {
		_, err := readRates(strings.NewReader(bad), date)
		require.Error(t, err)
	}
	calls := 0
	client := &http.Client{Transport: rateTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, referenceURL, r.URL.String())
		require.Empty(t, r.Header)
		code := 200
		if calls > 1 {
			code = 503
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(sample))}, nil
	})}
	var cache rateCache
	rates := cache.load(t.Context(), client, date)
	require.Equal(t, &referenceRates{"2026-10-09", map[string]string{"EUR": "1", "USD": "1.20", "JPY": "142.200"}}, rates)
	require.Same(t, rates, cache.load(t.Context(), client, date.Add(59*time.Minute)))
	require.Nil(t, cache.load(t.Context(), client, date.Add(time.Hour)))
	require.Nil(t, cache.load(t.Context(), client, date.Add(time.Hour+time.Second)))
	require.Equal(t, 2, calls)
	for _, api := range []API{{CostManagement: true}, {Identity: &Identity{}, caller: subject{user: "alice"}}, {Identity: &Identity{}, CostManagement: true}} {
		w := httptest.NewRecorder()
		api.currencyRates(t.Context(), w)
		require.Equal(t, 403, w.Code)
	}
}
func TestLiveReferenceRates(t *testing.T) {
	if os.Getenv("AGW_TEST_ECB") != "1" {
		t.Skip("set AGW_TEST_ECB=1 to check the public daily feed")
	}
	var cache rateCache
	result := cache.load(t.Context(), rateClient, time.Now().UTC())
	require.NotNil(t, result)
	t.Log(result.Date, len(result.Rates))
}
