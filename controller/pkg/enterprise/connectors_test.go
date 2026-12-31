package enterprise

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func TestConnectorAPI(t *testing.T) {
	t.Setenv("PRODUCT_AGENTGATEWAY_FEATURES_CONNECTORS_ENABLED", "true")
	t.Setenv("AGENTGATEWAY_IDENTITY_SERVICE", "gateway-identity")
	t.Setenv("AGENTGATEWAY_NAMESPACE", "shared")
	p, id := testIdentity(t)
	if id.connectors.host != "gateway-identity.shared.svc:7778" {
		t.Fatal(id.connectors.host)
	}
	handler, err := NewUI(fstest.MapFS{"index.html": {}}, API{Identity: id, Operator: Operator{Namespace: "red"}})
	if err != nil {
		t.Fatal(err)
	}
	const grant = "01a19d25-6e06-7501-a464-3c8ebe2f27f9"
	alice := p.sign(fields{"sub": "a", "aud": []string{"agentgateway-connectors", "account"}})
	bob := p.sign(fields{"sub": "b", "aud": "agentgateway-connectors"})
	other := p.sign(fields{"aud": "wrong"})
	for code, token := range map[int]string{403: alice, 200: p.sign(fields{"sub": "a", "aud": "browser"})} {
		r := httptest.NewRequest("GET", "/api/runtime", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("management API: expected %d got %d", code, w.Code)
		}
	}
	id.browser.sessions.Add("cookie", browserSession{forwardToken: alice, expires: time.Now().Add(time.Minute)})
	calls := 0
	revoked := false
	id.connectors.transport = rateTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Host != id.connectors.host || r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-User") != "" {
			t.Fatal("leaked browser headers or changed host")
		}
		w := httptest.NewRecorder()
		auth := r.Header.Get("Authorization")
		if auth == "Bearer "+other {
			http.Error(w, "invalid audience", 401)
			return w.Result(), nil
		}
		if auth != "Bearer "+alice && auth != "Bearer "+bob {
			t.Fatal("unexpected identity")
		}
		switch r.URL.Path {
		case "/connectors/v1/grants/" + grant:
			if auth != "Bearer "+alice {
				http.Error(w, "private detail", 403)
			} else {
				revoked = true
				w.WriteHeader(204)
			}
		case "/connectors/v1/grants":
			if revoked && auth == "Bearer "+alice {
				io.WriteString(w, "[]")
			} else {
				io.WriteString(w, `[{"status":"authorized"}]`)
			}
		case "/connectors/v1/me":
			io.WriteString(w, `{"admin":false}`)
		case "/connectors/v1/targets":
			http.Redirect(w, r, "https://other.invalid", 302)
		case "/connectors/v1/status":
			if r.URL.Query().Get("audience") != "solo-connector://g/k/ns/name/github" {
				t.Fatal("bad audience")
			}
			http.Error(w, "internal", 503)
		default:
			t.Fatal(r.URL.Path)
		}
		return w.Result(), nil
	})
	check := func(method, path, token string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/connectors/v1/"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "cookie"})
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-Forwarded-User", "admin")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != code || w.Header().Get("Location") != "" || w.Header().Get("Content-Security-Policy") == "" || strings.Contains(body, "private") || strings.Contains(body, "internal") {
			t.Fatalf("%s %d", path, w.Code)
		}
		return body
	}
	r := httptest.NewRequest("DELETE", "/api/connectors/v1/grants/"+grant, nil)
	r.Header.Set("Authorization", alice)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("accepted a bare credential")
	}
	check("DELETE", "grants/"+grant, "", 401)
	check("GET", "grants", "invalid token", 401)
	check("GET", "grants?user=other", alice, 400)
	check("GET", "status?audience=x&audience=y", alice, 400)
	check("GET", "status?audience=solo-connector%3A%2F%2F", alice, 400)
	check("GET", "status?audience=solo-connector%3A%2F%2Fg%20", alice, 400)
	check("DELETE", "grants/a%2Fb", alice, 400)
	check("POST", "exchange", alice, 404)
	if calls != 0 {
		t.Fatal("invalid request forwarded")
	}
	check("GET", "grants", other, 401)
	check("GET", "me", alice, 200)
	check("GET", "targets", alice, 502)
	check("GET", "status?audience=solo-connector%3A%2F%2Fg%2Fk%2Fns%2Fname%2Fgithub", alice, 503)
	check("DELETE", "grants/"+grant, bob, 403)
	if check("GET", "grants", "", 200) == "[]" {
		t.Fatal("foreign revoke succeeded")
	}
	check("DELETE", "grants/"+grant, alice, 204)
	if check("GET", "grants", "", 200) != "[]" || check("GET", "grants", bob, 200) == "[]" {
		t.Fatal("cross-user revocation")
	}
}

func TestConnectorBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("requires UI and Playwright")
	}
	p, id := testIdentity(t)
	api := API{Identity: id, Operator: Operator{Namespace: "red"}}
	token := p.sign(nil)
	off := bearerUI(t, api, token)
	// The browser uses a signed test identity and the real UI service. Only
	// Identity Service is replaced here, using targets from the public guide.
	issuer, on := testIdentity(t)
	api.Identity = on
	on.connectors = &connectorService{host: "identity.shared.svc:7778", transport: rateTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/connectors/v1/targets":
			var rows []fields
			for _, item := range [][3]string{{"GitHub", "dev-tools", "github"}, {"Jira", "dev-tools", "jira"}, {"Petstore", "petstore", "pets"}, {"Wiki", "wiki-mcp", "pages"}, {"Wiki", "wiki-mcp", "search"}} {
				rows = append(rows, fields{
					"audience":  "solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/" + item[1] + "/" + item[2],
					"connector": fields{"displayName": item[0]},
					"target":    fields{"namespace": "ai-platform", "name": item[1], "kind": "EnterpriseAgentgatewayBackend", "section": item[2]},
					"grant":     fields{"status": "unauthorized"},
				})
			}
			respond(w, rows)
		case "/connectors/v1/grants":
			io.WriteString(w, "[]")
		default:
			w.WriteHeader(404)
		}
		return w.Result(), nil
	})}
	origin := bearerUI(t, api, issuer.sign(nil))
	cmd := exec.CommandContext(t.Context(), "node", "connectors.cjs", off, origin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestConnectorAdmin(t *testing.T) {
	p, id := testIdentity(t)
	admin := p.sign(fields{"Groups": []string{"admins"}})
	delegated := p.sign(fields{"Groups": []string{"admins"}, "act": fields{"sub": "agent"}})
	id.browser.sessions.Add("cookie", browserSession{forwardToken: admin, expires: time.Now().Add(time.Minute)})
	const base = "/connectors/v1/admin/"
	var requests atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-User") != "" {
			t.Error("forwarded browser headers")
		}
		if r.Header.Get("Authorization") != "Bearer "+admin {
			http.Error(w, "private upstream details", 403)
			return
		}
		if r.Method == "POST" && r.URL.Path == base+"revoke" {
			raw, err := io.ReadAll(r.Body)
			if err != nil || r.Header.Get("Content-Type") != "application/json" || string(raw) != `{"subject":{"issuer":"https://id.example","value":"alice","claim":"sub"}}` {
				t.Error("changed revocation scope")
			}
			w.WriteHeader(204)
			return
		}
		respond(w, fields{"uri": r.URL.RequestURI()})
	}))
	defer service.Close()
	id.connectors = &connectorService{host: strings.TrimPrefix(service.URL, "http://"), transport: service.Client().Transport}
	handler, err := NewUI(fstest.MapFS{"index.html": {}}, API{Identity: id})
	check(t, err)
	call := func(method, path, token, body string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api"+base+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "cookie"})
		r.Header.Set("X-Forwarded-User", "admin")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code || strings.Contains(w.Body.String(), "private") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s expected %d got %d", path, code, w.Code)
		}
		return w.Body.String()
	}
	call("GET", "targets", "", "", 401)
	call("POST", "revoke", "", `{"all":true}`, 401)
	call("POST", "revoke", admin, "", 415)
	call("POST", "revoke?all=true", admin, `{"all":true}`, 400)
	call("DELETE", "grants", admin, "", 404)
	for _, path := range []string{"grants?subject=a&subject=b", "grants?owner=a", "audit?limit=501", "audit?limit=0", "audit?after=", "targets?issuer=x"} {
		call("GET", path, admin, "", 400)
	}
	for _, body := range []string{`{}`, `{"all":false}`, `{"all":true,"subject":null}`, `{"all":false,"all":true}`, `{"subject":{"issuer":"id","value":" "}}`, `{"subject":{"issuer":"id","value":"a","claim":null}}`, `{"audience":"https://other"}`, strings.Repeat(" ", 65536) + `{"all":true}`} {
		call("POST", "revoke", admin, body, 400)
	}
	if requests.Load() != 0 {
		t.Fatal("forwarded invalid request")
	}
	for _, path := range []string{"targets", "grants?audience=solo-connector%3A%2F%2Fg%2Fk%2Fn%2Fm&issuer=https%3A%2F%2Fid.example&status=authorized&subject=alice", "audit?after=a%2Bb%3D&limit=500"} {
		var got struct{ URI string }
		check(t, json.Unmarshal([]byte(call("GET", path, admin, "", 200)), &got))
		if got.URI != base+path {
			t.Fatalf("filter mismatch: %s", got.URI)
		}
	}
	for _, body := range []string{
		call("GET", "targets", delegated, "", 403),
		call("POST", "revoke", delegated, `{"all":true}`, 403),
	} {
		var denial map[string]string
		check(t, json.Unmarshal([]byte(body), &denial))
		if len(denial) != 2 || denial["error"] != "access_denied" || denial["error_description"] != "not an admin" {
			t.Fatal("unexpected admin denial")
		}
	}
	call("POST", "revoke", admin, `{"subject":{"issuer":"https://id.example","value":"alice","claim":"sub"}}`, 204)
	for _, body := range []string{`{"audience":"solo-connector://g/k/ns/name/tool"}`, `{"subject":{"issuer":"https://id.example","value":"alice"}}`, `{"all":true}`} {
		if !validRevocation([]byte(body)) {
			t.Fatal("refused documented scope")
		}
	}
}

// Exercise PKCE and the cookie-to-bearer handoff together. The fixture starts
// with independent, existing grants for the same target, as in the revoke guide.
func TestConnectorSessions(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("requires UI and Playwright")
	}
	t.Setenv("PRODUCT_AGENTGATEWAY_FEATURES_CONNECTORS_ENABLED", "true")
	t.Setenv("AGENTGATEWAY_IDENTITY_SERVICE", "gateway-identity")
	p, id := testIdentity(t)
	const grantID = "01a19d25-6e06-7501-a464-3c8ebe2f27f9"
	const audience = "solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/dev-tools/github"
	var revoked atomic.Bool
	id.connectors.transport = rateTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		token, err := id.accessToken(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil || len(token.Audience) != 1 || token.Audience[0] != "api" ||
			(token.Subject != "user-alice" && token.Subject != "user-bob") || r.Header.Get("Cookie") != "" {
			t.Error("expected the signed user's access token only")
			w.WriteHeader(401)
			return w.Result(), nil
		}
		target := fields{"namespace": "ai-platform", "name": "dev-tools", "kind": "EnterpriseAgentgatewayBackend", "section": "github"}
		status := "authorized"
		if token.Subject == "user-alice" && revoked.Load() {
			status = "revoked"
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /connectors/v1/targets":
			respond(w, []fields{{"target": target, "audience": audience, "connector": fields{"displayName": "GitHub"}, "grant": fields{"status": status}}})
		case "GET /connectors/v1/grants":
			respond(w, []fields{{"target": target, "audience": audience, "status": status}})
		case "DELETE /connectors/v1/grants/" + grantID:
			if token.Subject != "user-alice" {
				w.WriteHeader(403)
			} else {
				revoked.Store(true)
				w.WriteHeader(204)
			}
		default:
			t.Error("unexpected connector request")
			w.WriteHeader(404)
		}
		return w.Result(), nil
	})
	ui, err := NewUI(os.DirFS(os.Getenv("AGW_UI_DIST")), API{Identity: id, Operator: Operator{Namespace: "red"}})
	check(t, err)
	srv := httptest.NewTLSServer(ui)
	defer srv.Close()
	cmd := exec.CommandContext(t.Context(), "node", "connector-sessions.cjs", srv.URL, p.URL, audience, grantID)
	cmd.Env = append(os.Environ(), "ALICE_FIXTURE="+p.sign(fields{"sub": "user-alice"}), "BOB_FIXTURE="+p.sign(fields{"sub": "user-bob"}))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
