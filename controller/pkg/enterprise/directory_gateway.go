package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// The same authenticated gateway owns directory mutations in both modes.
// Never send a service credential or expose the general configuration API.
type directoryGateway struct {
	origin    string
	transport http.RoundTripper
}

func newDirectoryGateway(origin string) (*directoryGateway, error) {
	u, err := url.Parse(origin)
	if err != nil || origin != "https://"+u.Host || len(validation.IsDNS1123Subdomain(u.Hostname())) != 0 || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("AGW_DIRECTORY_ORIGIN must be an HTTPS origin")
	}
	return &directoryGateway{origin: origin, transport: &http.Transport{IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 32 << 10}}, nil
}

func (g *directoryGateway) serve(ctx context.Context, w http.ResponseWriter, r *http.Request, token, subject string) {
	if token == "" || subject == "" {
		http.Error(w, "Directory authentication required", 403)
		return
	}
	const root = "/api/config/access"
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || r.URL.RawPath != "" {
		http.Error(w, "Invalid directory request", 400)
		return
	}
	write := r.Method == http.MethodPut && r.URL.Path == root
	var data []byte
	switch {
	case write:
		expected, err := url.PathUnescape(r.Header.Get("X-Agentgateway-Expected-Subject"))
		var user string
		if err != nil || json.Unmarshal([]byte(expected), &user) != nil || user != subject {
			http.Error(w, "The signed-in account changed. Refresh before saving.", 412)
			return
		}
		if _, err := strconv.ParseUint(r.Header.Get("If-Match"), 10, 64); err != nil {
			http.Error(w, "Directory version required", 412)
			return
		}
		data, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || !json.Valid(data) {
			http.Error(w, "Invalid directory change", 400)
			return
		}
		q = url.Values{"waitForReload": {"true"}}
	case r.Method == "GET" && r.URL.Path == root:
		q = nil
	case r.Method == "GET" && (r.URL.Path == root+"/activity" || r.URL.Path == root+"/directory"):
		allowedKeys := map[string]bool{
			"organization": true, "workspace": true, "q": true, "search": true,
			"limit": true, "cursor": true, "from": true, "to": true,
			"actor": true, "user": true, "action": true, "format": true,
		}
		for key := range q {
			if !allowedKeys[key] {
				http.Error(w, "Invalid directory filter", 400)
				return
			}
		}
	default:
		http.NotFound(w, r)
		return
	}
	target := g.origin + r.URL.Path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(data))
	if err != nil {
		http.Error(w, "Invalid directory request", 400)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if write {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", r.Header.Get("If-Match"))
		req.Header.Set("X-Agentgateway-Expected-Subject", r.Header.Get("X-Agentgateway-Expected-Subject"))
	}
	res, err := g.transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "Directory unavailable. Refresh before retrying.", 503)
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || (res.StatusCode >= 300 && res.StatusCode < 400) {
		http.Error(w, "Directory unavailable. Refresh before retrying.", 502)
		return
	}
	if res.StatusCode == 401 || res.StatusCode == 403 {
		http.Error(w, "Directory access denied", 403)
		return
	}
	const limit = 8 << 20
	response, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(response) > limit {
		http.Error(w, "Incomplete directory response", 502)
		return
	}
	if res.StatusCode >= 500 {
		// The write can commit before the gateway reload fails. Preserve its
		// one-time result so the UI can warn instead of retrying issuance.
		var saved struct {
			Error    string
			Response *struct{ Generation *int64 }
		}
		if !write || (res.StatusCode != 500 && res.StatusCode != 504) || json.Unmarshal(response, &saved) != nil || saved.Error == "" || saved.Response == nil || saved.Response.Generation == nil {
			http.Error(w, "Directory unavailable. Refresh before retrying.", 502)
			return
		}
	} else if res.StatusCode >= 400 {
		msg := strings.TrimSpace(string(response))
		if len(msg) > 4096 {
			msg = msg[:4096]
		}
		if msg == "" {
			msg = "Directory request rejected"
		}
		http.Error(w, msg, res.StatusCode)
		return
	}
	if !json.Valid(response) {
		http.Error(w, "Invalid directory response", 502)
		return
	}
	if !write && r.URL.Path == root {
		var result struct {
			Principal struct {
				Subject       string
				PlatformAdmin *bool
			}
		}
		if json.Unmarshal(response, &result) != nil || result.Principal.Subject != subject || result.Principal.PlatformAdmin == nil {
			http.Error(w, "Directory identity mismatch", 403)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(response)
}
