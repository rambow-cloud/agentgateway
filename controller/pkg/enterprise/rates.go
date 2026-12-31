package enterprise

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const referenceURL = "https://www.ecb.europa.eu/stats/eurofxref/eurofxref-daily.xml"

// Keep decimal strings as published. One EUR is the common denominator.
type referenceRates struct {
	Date  string            `json:"date"`
	Rates map[string]string `json:"rates"`
}

var currencyCode = regexp.MustCompile("^[A-Z]{3}$")
var ratePattern = regexp.MustCompile(`^[0-9]{1,8}([.][0-9]{1,10})?$`)
var nonzero = regexp.MustCompile("[1-9]")

func readRates(body io.Reader, now time.Time) (*referenceRates, error) {
	var envelope struct {
		Day struct {
			Date   string `xml:"time,attr"`
			Quotes []struct {
				Code string `xml:"currency,attr"`
				Rate string `xml:"rate,attr"`
			} `xml:"Cube"`
		} `xml:"Cube>Cube"`
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(data) > limit || xml.Unmarshal(data, &envelope) != nil {
		return nil, errors.New("invalid rate feed")
	}
	day := envelope.Day
	date, err := time.Parse(time.DateOnly, day.Date)
	if err != nil || date.After(now) || now.Sub(date) >= 7*24*time.Hour {
		return nil, errors.New("invalid rate date")
	}
	result := &referenceRates{Date: day.Date, Rates: map[string]string{"EUR": "1"}}
	for _, q := range day.Quotes {
		if !currencyCode.MatchString(q.Code) || !ratePattern.MatchString(q.Rate) || !nonzero.MatchString(q.Rate) || result.Rates[q.Code] != "" {
			return nil, errors.New("invalid reference rate")
		}
		result.Rates[q.Code] = q.Rate
	}
	if result.Rates["USD"] == "" {
		return nil, errors.New("missing USD rate")
	}
	return result, nil
}

type rateCache struct {
	mu    sync.Mutex
	next  time.Time
	rates *referenceRates
}

var dailyRates rateCache
var rateClient = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Only a user opening the currency selector triggers a fetch. No request
// headers, identities, budget amounts or query parameters leave the cluster.
func (c *rateCache) load(ctx context.Context, client *http.Client, now time.Time) *referenceRates {
	c.mu.Lock()
	if now.Before(c.next) {
		cached := c.rates
		c.mu.Unlock()
		return cached
	}
	// Fail closed immediately on refresh window expiry and avoid holding the lock during HTTP I/O.
	c.rates = nil
	c.next = now.Add(time.Minute)
	c.mu.Unlock()
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, referenceURL, nil)
	if err != nil {
		return nil
	}
	response, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil
	}
	rates, err := readRates(response.Body, now)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	c.rates = rates
	c.next = now.Add(time.Hour)
	published, _ := time.Parse(time.DateOnly, rates.Date) // validated by readRates
	if expiry := published.Add(7 * 24 * time.Hour); expiry.Before(c.next) {
		c.next = expiry
	}
	c.mu.Unlock()
	return rates
}

func (a *API) currencyRates(ctx context.Context, w http.ResponseWriter) {
	if a.Identity == nil || !a.CostManagement || a.caller.user == "" {
		http.Error(w, "Resource unavailable", http.StatusForbidden)
		return
	}
	rates := dailyRates.load(ctx, rateClient, time.Now().UTC())
	if rates == nil {
		http.Error(w, "Daily reference rates unavailable", http.StatusServiceUnavailable)
		return
	}
	respond(w, rates)
}
