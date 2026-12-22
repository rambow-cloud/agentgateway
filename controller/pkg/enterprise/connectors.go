package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Identity Service owns grants. Never expose its token exchange port as a general proxy.
type connectorService struct {
	host      string
	transport http.RoundTripper
}

func connectors(namespace string) (*connectorService, error) {
	service := os.Getenv("AGENTGATEWAY_IDENTITY_SERVICE")
	if len(validation.IsDNS1035Label(service)) != 0 || len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, errors.New("invalid identity service or controller namespace")
	}
	return &connectorService{host: service + "." + namespace + ".svc:7778", transport: &http.Transport{
		IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 32 << 10,
	}}, nil
}

func (id *Identity) connectorAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	path := strings.TrimPrefix(r.URL.Path, "/api")
	query, err := url.ParseQuery(r.URL.RawQuery)
	valid := err == nil && r.URL.RawPath == "" && len(query) == 0
	switch {
	case r.Method == "GET" && (path == "/connectors/v1/me" || path == "/connectors/v1/grants" || path == "/connectors/v1/targets"):
	case r.Method == "GET" && path == "/connectors/v1/status":
		valid = err == nil && r.URL.RawPath == "" && len(query) == 1 &&
			len(query["audience"]) == 1 && strings.HasPrefix(query.Get("audience"), "solo-connector://")
	case r.Method == "DELETE" && strings.HasPrefix(path, "/connectors/v1/grants/"):
		key := strings.TrimPrefix(path, "/connectors/v1/grants/")
		valid = valid && len(key) == 36 && uuid.Validate(key) == nil
	default:
		http.NotFound(w, r)
		return
	}
	if !valid {
		http.Error(w, "Invalid connector request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	var token string
	switch len(r.Header.Values("Authorization")) {
	case 0:
		if r.Method == "GET" {
			session, ok := id.browser.session(w, r)
			if !ok {
				return
			}
			token = session.connectorToken
		}
	case 1:
		// EnterpriseIdentityConfig.trust can accept agent tokens that must
		// never authenticate to the management API.
		if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			token = raw
		}
	}
	if token == "" || strings.ContainsAny(token, " \t,") {
		http.Error(w, "Bearer token required", http.StatusUnauthorized)
		return
	}

	// A fresh request carries no UI cookies, forwarding headers or user-supplied host.
	target := url.URL{Scheme: "http", Host: id.connectors.host, Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), nil)
	if err != nil {
		http.Error(w, "Invalid connector request", http.StatusBadRequest)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := id.connectors.transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "Identity service unavailable", http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNoContent && r.Method == "DELETE":
		w.WriteHeader(http.StatusNoContent)
		return
	case res.StatusCode >= 400 && res.StatusCode < 600:
		http.Error(w, "Connector request rejected", res.StatusCode)
		return
	case res.StatusCode == http.StatusOK && r.Method == "GET":
		const limit = 4 << 20
		body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err == nil && len(body) <= limit && json.Valid(body) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
	}
	http.Error(w, "Invalid identity service response", http.StatusBadGateway)
}
