package enterprise

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

const groupMapper = "has(claims.Groups) ? claims.Groups.transformList(i, v, v in rolesMap, rolesMap[v]) : []"

func TestSubject(t *testing.T) {
	mapping := roleMapping{groupMapper, map[string]string{"admins": "global.Admin", "Team": "global.Reader"}, []string{"global.Writer"}}
	id, err := newIdentity("email", "groups", mapping)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []any{"Team", []any{"Team"}} {
		s, err := id.resolve(fields{"email": "A@Org", "groups": group, "Groups": []any{"admins", "team", "Team"}})
		if err != nil || s.user != "A@Org" || !slices.Equal(s.groups, []string{"Team"}) || !slices.Equal(s.roles, []string{"global.Admin", "global.Reader", "global.Writer"}) {
			t.Fatal(s, err)
		}
	}
	s, err := id.resolve(fields{"email": "A"})
	if err != nil || len(s.groups) != 0 || !slices.Equal(s.roles, mapping.DefaultRoles) {
		t.Fatal(s, err)
	}
	for _, invalid := range []fields{{}, {"email": " "}, {"email": 42}, {"email": "a", "groups": false}, {"email": "a", "groups": []any{1}}} {
		if _, err := id.resolve(invalid); err == nil {
			t.Fatal(invalid)
		}
	}
	for _, expr := range []string{"not valid", "true", "[1]"} {
		if _, err := newIdentity("sub", "Groups", roleMapping{RoleMapper: expr}); err == nil {
			t.Fatal(expr)
		}
	}
	id, err = newIdentity("sub", "Groups", roleMapping{RoleMapper: "claims.roles"})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{nil, 1, "global.Admin", []any{false}} {
		if _, err := id.resolve(fields{"sub": "u", "roles": v}); err == nil {
			t.Fatal(v)
		}
	}
}

// Serve discovery, JWKS and a public-client PKCE flow on loopback only.
type testIssuer struct {
	*httptest.Server
	mu   sync.Mutex
	key  *rsa.PrivateKey
	kid  string
	auth url.Values
	user string
}

func (p *testIssuer) rotate(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.key, p.kid = key, rand.Text()
}

func (p *testIssuer) sign(overrides fields) string {
	claims := jwt.MapClaims{"iss": p.URL, "aud": "api", "sub": "subject", "preferred_username": p.user, "Groups": []string{"readers"}, "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()}
	for k, v := range overrides {
		claims[k] = v
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = p.kid
	signed, err := token.SignedString(p.key)
	if err != nil {
		panic(err)
	}
	return signed
}

func (p *testIssuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		respond(w, fields{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys", "end_session_endpoint": p.URL + "/end"})
	case "/keys":
		respond(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: p.kid, Use: "sig", Algorithm: "RS256"}}})
	case "/authorize":
		p.auth = r.URL.Query()
		if p.auth.Get("client_id") != "browser" || p.auth.Get("scope") != "openid profile email groups" || p.auth.Get("code_challenge_method") != "S256" {
			http.Error(w, "client", 400)
			return
		}
		http.Redirect(w, r, p.auth.Get("redirect_uri")+"?code=fixture&state="+p.auth.Get("state"), 302)
	case "/token":
		if r.PostFormValue("client_id") != "browser" || r.PostFormValue("client_secret") != "" || r.PostFormValue("redirect_uri") != p.auth.Get("redirect_uri") || oauth2.S256ChallengeFromVerifier(r.PostFormValue("code_verifier")) != p.auth.Get("code_challenge") {
			http.Error(w, "exchange", 400)
			return
		}
		claims := fields{"aud": "browser", "nonce": p.auth.Get("nonce"), "sub": "user-" + p.user}
		if p.user == "unmapped" {
			claims["Groups"] = []string{"none"}
		}
		respond(w, fields{"access_token": p.sign(fields{"sub": claims["sub"], "preferred_username": "other", "Groups": []string{}}), "token_type": "Bearer", "id_token": p.sign(claims)})
	case "/end":
		if p.user == "bob" {
			p.user = "unmapped"
		} else {
			p.user = "bob"
		}
		http.Redirect(w, r, r.URL.Query().Get("post_logout_redirect_uri"), 302)
	default:
		http.NotFound(w, r)
	}
}

func testIdentity(t *testing.T) (*testIssuer, *Identity) {
	t.Helper()
	return testIdentityWithClaim(t, "preferred_username")
}

func testIdentityWithClaim(t *testing.T, claim string) (*testIssuer, *Identity) {
	t.Helper()
	p := &testIssuer{user: "alice"}
	p.rotate(t)
	p.Server = httptest.NewTLSServer(p)
	t.Cleanup(p.Close)
	for k, v := range map[string]string{"KAGENT_ENTERPRISE_UI_OIDC_ISSUER": p.URL, "KAGENT_ENTERPRISE_UI_OIDC_CLIENT_ID": "backend", "KAGENT_ENTERPRISE_UI_OIDC_UI_CLIENT_ID": "browser", "KAGENT_ENTERPRISE_UI_OIDC_AUDIENCE": "api", "MANAGEMENT_RBAC_USER_CLAIM": claim, "MANAGEMENT_RBAC_GROUPS_CLAIM": "Groups", "MANAGEMENT_RBAC_MODE": "coarse", "RBAC_CONFIG_MAP_NAME": "roles", "ADDITIONAL_OIDC_SCOPES": "groups"} {
		t.Setenv(k, v)
	}
	cfg, _ := json.Marshal(roleMapping{RoleMapper: groupMapper, RoleMappings: map[string]string{"readers": "global.Reader", "writers": "global.Writer", "admins": "global.Admin"}})
	k := fake.NewClientset(&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "roles", Namespace: "red"}, Data: map[string]string{"config": string(cfg)}})
	secret := filepath.Join(t.TempDir(), "secret")
	if _, err := loadIdentity(t.Context(), k, "red", secret, p.Client()); err == nil {
		t.Fatal("missing credential")
	}
	if err := os.WriteFile(secret, []byte("confidential"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := loadIdentity(t.Context(), k, "red", secret, p.Client())
	if err != nil {
		t.Fatal(err)
	}
	return p, id
}

func TestSubjectClaim(t *testing.T) {
	p, id := testIdentityWithClaim(t, "sub")
	for _, name := range []string{"alice", "admin", ""} {
		token, err := id.accessToken(t.Context(), p.sign(fields{"preferred_username": name}))
		check(t, err)
		s, err := id.subjectFor(token)
		check(t, err)
		if s.user != "subject" || s.actor.sub != s.user || !slices.Equal(s.roles, []string{"global.Reader"}) {
			t.Fatal(s)
		}
	}
}

func TestBearer(t *testing.T) {
	p, id := testIdentity(t)
	api := API{Identity: id, Operator: Operator{Namespace: "red"}}
	check := func(overrides fields, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/runtime", nil)
		r.Header.Set("Authorization", "Bearer "+p.sign(overrides))
		r.Header.Set("X-Forwarded-User", "admin")
		api.ServeHTTP(w, r)
		if w.Code != code || strings.Contains(w.Body.String(), "admin") || (code == 200 && !strings.Contains(w.Body.String(), `"canLogout":false`)) {
			t.Fatal(w.Code, w.Body)
		}
	}
	for _, aud := range []any{"browser", "backend", []string{"other", "api"}} {
		check(fields{"aud": aud}, 200)
	}
	p.rotate(t)
	check(nil, 200)
	for _, invalid := range []fields{{"iss": "https://other"}, {"exp": 1}, {"aud": "other"}, {"preferred_username": ""}, {"Groups": []string{"unknown"}}, {"Groups": nil}, {"sub": ""}} {
		check(invalid, 403)
	}
}

func TestLogin(t *testing.T) {
	_, id := testIdentity(t)
	lists := map[schema.GroupVersionResource]string{}
	for _, gvr := range inventory {
		lists[gvr] = "ResourceList"
	}
	api := API{Identity: id, Operator: Operator{Namespace: "red", Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists)}}
	var dist = os.DirFS(os.Getenv("AGW_UI_DIST"))
	browser := os.Getenv("AGW_TEST_BROWSER") == "1"
	if !browser {
		dist = fstest.MapFS{"index.html": {Data: []byte("<head>")}}
	}
	handler, err := NewUI(dist, api)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/auth/login?returnTo=//evil.invalid", nil))
	location, err := url.Parse(w.Header().Get("Location"))
	if err != nil || location.Query().Get("client_id") != "browser" || strings.Contains(location.String(), "confidential") {
		t.Fatal("invalid client")
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatal("unsafe cookie")
	}
	c, _ := id.browser.challenges.Get(cookie.Value)
	if c.returnTo != "/ui/" {
		t.Fatal(c.returnTo)
	}
	for _, path := range []string{"/callback?code=x&state=bad", "/callback?error=access_denied&state=" + c.state, "/callback?code=x&state=" + c.state} {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(cookie)
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 303 || w.Header().Get("Location") != "/ui/login?status=failed" {
			t.Fatal(w.Code, path)
		}
	}
	if browser {
		srv := httptest.NewTLSServer(handler)
		defer srv.Close()
		cmd := exec.CommandContext(t.Context(), "node", "login.cjs", srv.URL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

func TestCostAccess(t *testing.T) {
	issuer, id := testIdentity(t)
	id.cluster = "local"
	lists := map[schema.GroupVersionResource]string{enterpriseBudgets: "EnterpriseAgentgatewayBudgetList", secrets: "SecretList", namespaceResource: "NamespaceList"}
	for _, gvr := range resources {
		lists[gvr] = "ResourceList"
	}
	api := API{Identity: id, Operator: Operator{Namespace: "red", Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists)}}
	for kind, spec := range map[string]fields{
		"budgets": {"limit": fields{"amount": int64(100000), "unit": "Tokens"}, "window": fields{"unit": "Month", "timeZone": "UTC", "alignment": "Calendar"}, "reserve": int64(1000), "onBudgetExceeded": "Block"},
		"roles":   {"roles": []any{"developer"}, "subjects": []any{fields{"virtualKey": "design-key", "user": "alice"}}},
	} {
		obj := &object{Object: fields{"apiVersion": Group + "/" + Version, "kind": "EnterpriseAgentgateway" + kinds[kind], "spec": spec}}
		obj.SetName("design-" + kind)
		obj.SetLabels(map[string]string{managedBy: uiOwner})
		obj.SetNamespace("red")
		if _, err := api.namespaced(resources[kind]).Create(t.Context(), obj, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var origins []string
	for _, tc := range []struct {
		group             string
		enabled, readOnly bool
		budgets, keys     string
	}{
		{"readers", true, false, "view", ""},
		{"writers", true, false, "manage", ""},
		{"admins", true, false, "manage", "manage"},
		{"admins", true, true, "view", "view"},
		{"admins", false, false, "", ""},
	} {
		api.CostManagement = tc.enabled
		api.DisableCostWrites = tc.readOnly
		token := issuer.sign(fields{"preferred_username": tc.group, "Groups": []string{tc.group}})
		user, allowed := api.permissions(t.Context(), token)
		if user != tc.group || allowed == nil || allowed("access", "list", "") {
			t.Fatal(tc)
		}
		for resource, level := range map[string]string{"budgets": tc.budgets, "roles": tc.keys} {
			for _, verb := range []string{"get", "list", "create", "delete"} {
				want := level == "manage" || (level == "view" && (verb == "get" || verb == "list"))
				if allowed(resource, verb, "test") != want {
					t.Fatal(tc, resource, verb)
				}
			}
			if level != "manage" {
				r := httptest.NewRequest("POST", "/api/"+resource+"/test", nil)
				r.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				api.ServeHTTP(w, r)
				if w.Code != http.StatusForbidden {
					t.Fatal(tc, resource, w.Code)
				}
			}
		}
		if os.Getenv("AGW_TEST_BROWSER") == "1" {
			origins = append(origins, bearerUI(t, api, token))
		}
	}
	if len(origins) > 0 {
		if out, err := exec.CommandContext(t.Context(), "node", append([]string{"cost-access.cjs"}, origins...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

func bearerUI(t *testing.T, api API, token string) string {
	t.Helper()
	ui, err := NewUI(os.DirFS(os.Getenv("AGW_UI_DIST")), api)
	if err != nil {
		t.Fatal(err)
	}
	// Local signed fixtures exercise the real bearer authorization path.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		ui.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}
