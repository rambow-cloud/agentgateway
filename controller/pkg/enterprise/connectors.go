package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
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

func connectorFilters(query url.Values, allowed ...string) bool {
	for key, values := range query {
		if !slices.Contains(allowed, key) || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			return false
		}
	}
	return true
}

func validConnectorAudience(audience string) bool {
	return strings.HasPrefix(audience, "solo-connector://") &&
		len(audience) > len("solo-connector://") &&
		strings.TrimSpace(audience) == audience
}

// Reject ambiguous bulk requests before sending any credential to Identity Service.
func validRevocation(raw []byte) bool {
	var scope map[string]any
	problems, err := kjson.UnmarshalStrict(raw, &scope)
	if err != nil || len(problems) != 0 || len(scope) != 1 {
		return false
	}
	if audience, ok := scope["audience"].(string); ok {
		return validConnectorAudience(audience)
	}
	if subject, ok := scope["subject"].(map[string]any); ok {
		for key, value := range subject {
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) == "" || (key != "issuer" && key != "value" && key != "claim") {
				return false
			}
		}
		return subject["issuer"] != nil && subject["value"] != nil
	}
	return scope["all"] == true
}

func (id *Identity) connectorAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	path := strings.TrimPrefix(r.URL.Path, "/api")
	query, err := url.ParseQuery(r.URL.RawQuery)
	admin := strings.HasPrefix(path, "/connectors/v1/admin/")
	valid := len(query) == 0
	switch {
	case r.Method == "GET" && (path == "/connectors/v1/me" || path == "/connectors/v1/grants" || path == "/connectors/v1/targets"):
	case r.Method == "GET" && path == "/connectors/v1/status":
		valid = len(query) == 1 &&
			len(query["audience"]) == 1 && validConnectorAudience(query.Get("audience"))
	case r.Method == "GET" && path == "/connectors/v1/admin/targets":
	case r.Method == "GET" && path == "/connectors/v1/admin/grants":
		valid = connectorFilters(query, "subject", "issuer", "audience", "status")
	case r.Method == "GET" && path == "/connectors/v1/admin/audit":
		valid = connectorFilters(query, "after", "limit")
		if query.Has("limit") {
			limit, e := strconv.Atoi(query.Get("limit"))
			valid = valid && e == nil && limit > 0 && limit <= 500
		}
	case r.Method == "POST" && path == "/connectors/v1/admin/revoke":
	case r.Method == "DELETE" && strings.HasPrefix(path, "/connectors/v1/grants/"):
		key := strings.TrimPrefix(path, "/connectors/v1/grants/")
		valid = valid && len(key) == 36 && uuid.Validate(key) == nil
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil || r.URL.RawPath != "" || !valid {
		http.Error(w, "Invalid connector request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	var token string
	switch len(r.Header.Values("Authorization")) {
	case 0:
		if r.Method == "GET" && !admin {
			session, ok := id.browser.session(w, r)
			if !ok {
				return
			}
			token = session.forwardToken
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
	var body io.Reader
	if r.Method == "POST" {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			http.Error(w, "Expected JSON", http.StatusUnsupportedMediaType)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil || !validRevocation(raw) {
			http.Error(w, "Invalid revocation scope", http.StatusBadRequest)
			return
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), body)
	if err != nil {
		http.Error(w, "Invalid connector request", http.StatusBadRequest)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := id.connectors.transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "Identity service unavailable", http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNoContent && r.Method != "GET":
		w.WriteHeader(http.StatusNoContent)
		return
	case admin && res.StatusCode == http.StatusForbidden:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"access_denied","error_description":"not an admin"}`)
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
