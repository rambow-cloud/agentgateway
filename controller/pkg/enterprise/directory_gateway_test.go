package enterprise

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDirectoryGateway(t *testing.T) {
	for _, origin := range []string{"http://host", "https://host/path", "https://user@host", "https://host?redirect=true"} {
		_, err := newDirectoryGateway(origin)
		require.Error(t, err)
	}
	t.Setenv("AGW_DIRECTORY_ORIGIN", "https://directory.example")
	p, id := testIdentity(t)
	token := p.sign(fields{"sub": "stable"})
	calls := 0
	id.directory.transport = rateTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "directory.example", r.URL.Host)
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Cookie"))
		require.Empty(t, r.Header.Get("X-Forwarded-User"))
		w := httptest.NewRecorder()
		switch r.Method {
		case "GET":
			respond(w, fields{"principal": fields{"platformAdmin": true, "subject": nil}, "users": "private"})
		case "PUT":
			deadline, ok := r.Context().Deadline()
			require.True(t, ok && time.Until(deadline) > 30*time.Second)
			require.Equal(t, "waitForReload=true", r.URL.RawQuery)
			if calls == 3 {
				w.WriteHeader(504)
				_, _ = io.WriteString(w, `{"error":"reload timeout","response":{"generation":2,"key":"fixture"}}`)
				break
			}
			http.Redirect(w, r, "https://elsewhere.invalid", 307)
		}
		return w.Result(), nil
	})
	api := API{Identity: id, Operator: Operator{Namespace: "red"}}
	check := func(method, path, sub string, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/config/access"+path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Cookie", "cookie=secret")
		r.Header.Set("X-Forwarded-User", "admin")
		r.Header.Set("If-Match", "1")
		r.Header.Set("X-Agentgateway-Expected-Subject", url.PathEscape(`"`+sub+`"`))
		api.ServeHTTP(w, r)
		require.Equal(t, code, w.Code)
		if code == 504 {
			require.Contains(t, w.Body.String(), `"key":"fixture"`)
		}
		require.NotContains(t, w.Body.String(), "private")
		require.Empty(t, w.Header().Get("Location"))
	}
	check("PUT", "", "alice", 412)
	check("PUT", "/directory", "stable", 404)
	check("GET", "/directory?unexpected=1", "stable", 400)
	check("GET", "/../secret", "stable", 404)
	require.Zero(t, calls)
	check("GET", "", "stable", 403)
	check("PUT", "?other=1", "stable", 502)
	check("PUT", "", "stable", 504)
	require.Equal(t, 3, calls)
	id.browser.sessions.Add("browser", browserSession{subject: subject{user: "display", actor: directoryActor{issuer: p.URL, sub: "stable"}, roles: []string{"global.Reader"}}, forwardToken: token, expires: time.Now().Add(time.Minute)})
	r := httptest.NewRequest("GET", "/api/config/access", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "browser"})
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	require.Equal(t, 403, w.Code)
	require.Equal(t, 4, calls)
}

// Run both copies of the shared UI against one real JWT-protected directory.
func sharedDirectory(t *testing.T) (*testIssuer, *Identity, string, string) {
	t.Helper()
	db, binary := os.Getenv("AGW_TEST_DIRECTORY_WRITE_URL"), os.Getenv("AGENTGATEWAY_BIN")
	if db == "" || binary == "" || os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("requires disposable PostgreSQL, gateway and Playwright")
	}
	p, id := testIdentity(t)
	keys := httptest.NewRecorder()
	p.ServeHTTP(keys, httptest.NewRequest("GET", "/keys", nil))
	tmp := t.TempDir()
	jwks := filepath.Join(tmp, "jwks")
	require.NoError(t, os.WriteFile(jwks, keys.Body.Bytes(), 0600))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().(*net.TCPAddr)
	require.NoError(t, listener.Close())
	config := fmt.Sprintf(`
config:
  rbac:
    issuer: %s
    admins: [alice]
  storage: {mode: hybrid}
  database:
    url: "${DATABASE_URL}"
gateways:
  management:
    bindAddress: 127.0.0.1
    port: %d
ui:
  gateways: management
  policies:
    jwtAuth:
      issuer: %s
      audiences: [api]
      jwks: {file: %s}
`, p.URL, addr.Port, p.URL, jwks)
	file := filepath.Join(tmp, "gateway.yaml")
	require.NoError(t, os.WriteFile(file, []byte(config), 0600))
	cmd := exec.CommandContext(t.Context(), binary, "-f", file)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+db, "ADMIN_ADDR=127.0.0.1:0", "STATS_ADDR=127.0.0.1:0", "READINESS_ADDR=127.0.0.1:0", "UI_FILE_READ_ONLY=true", "UI_READ_ONLY=false", "ADMIN_UI_ENABLED=true")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	origin := &url.URL{Scheme: "http", Host: addr.String()}
	proxy := httputil.NewSingleHostReverseProxy(origin)
	server := httptest.NewTLSServer(proxy)
	t.Cleanup(server.Close)
	id.directory = &directoryGateway{origin: server.URL, transport: server.Client().Transport}
	token := p.sign(fields{"sub": "alice", "preferred_username": "display", "exp": time.Now().Add(3 * time.Minute).Unix()})
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(direct.Close)
	require.Eventually(t, func() bool {
		req, _ := http.NewRequest("GET", origin.String()+"/api/config/access", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode == 200
	}, 15*time.Second, 200*time.Millisecond)
	return p, id, direct.URL, token
}

func TestSharedDirectoryBrowser(t *testing.T) {
	p, id, direct, token := sharedDirectory(t)
	api := API{Identity: id, Operator: Operator{Namespace: "red"}}
	managed := bearerUI(t, api, token)
	member := bearerUI(t, api, p.sign(fields{"sub": "dev", "exp": time.Now().Add(3 * time.Minute).Unix()}))
	provisioner := bearerUI(t, api, p.sign(fields{"sub": "sync-north", "exp": time.Now().Add(3 * time.Minute).Unix()}))
	if out, err := exec.CommandContext(t.Context(), "node", "directory.cjs", direct, managed, member, provisioner).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestMappingBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_MAPPING_BROWSER") != "1" {
		t.Skip("requires a fresh disposable directory database")
	}
	p, id, direct, token := sharedDirectory(t)
	ctx := t.Context()
	db, err := OpenDirectory(ctx, os.Getenv("AGW_TEST_DIRECTORY_WRITE_URL"))
	check(t, err)
	defer db.Close()
	script := func(name string) string {
		body, err := os.ReadFile(filepath.Join("../../../deploy/enterprise/directory", name+".sql"))
		check(t, err)
		return string(body)
	}
	for _, name := range []string{"up", "mappings"} {
		body := script(name)
		for _, include := range []string{"scope", "profiles", "page", "resolution", "mapping_page"} {
			body = strings.ReplaceAll(body, `\ir `+include+".sql", script(include))
		}
		_, err = db.Exec(ctx, body)
		check(t, err)
	}
	id.cluster = "mgmt-cluster"
	id.namespaces = []string{"platform", "research"}
	api := API{Identity: id, Operator: Operator{Namespace: "platform"}, CostManagement: true}
	disabled := bearerUI(t, api, token)
	api.Mappings = db
	_, err = db.Exec(ctx, `SELECT agw_directory_observe(current_schema(),'mgmt-cluster',agw_directory_scan(current_schema(),'mgmt-cluster'),
		'[{"uid":"12b71cab-a522-4666-8ba8-dfb6ef3534ad","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"platform","name":"assistant"},
		{"uid":"c201bd99-301b-4b48-a167-cbc4b8a38284","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"research","name":"chat"},
		{"uid":"10b648c3-c613-4409-8e5a-b6e46b2da284","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"research","name":"embeddings"}]','{costCenter}')`)
	check(t, err)
	admin := bearerUI(t, api, p.sign(fields{"sub": "alice", "Groups": []string{"admins"}}))
	reader := bearerUI(t, api, token)
	if out, err := exec.CommandContext(ctx, "node", "mappings.cjs", direct, disabled, admin, reader).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
