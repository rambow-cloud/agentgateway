package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"istio.io/istio/pkg/kube/krt"
	authn "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/agentgateway/agentgateway/api"
	agw "github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/utils/kubeutils"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func eventually(t *testing.T, f func() bool) {
	t.Helper()
	limit := time.Now().Add(15 * time.Second)
	for time.Now().Before(limit) {
		if f() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("operator did not converge")
}

const audience = "enterprise.agentgateway.dev"

func TestNamespaceController(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run with kube-apiserver and etcd")
	}
	base := "../../install/helm"
	isolated := false
	env := envtest.Environment{UseExistingCluster: &isolated, CRDDirectoryPaths: []string{filepath.Join(base, "agentgateway-enterprise/crds"), filepath.Join(base, "agentgateway-crds/files/crds")}, ErrorIfCRDPathMissing: true}
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
		check(t, err)
		env.CRDDirectoryPaths = append(env.CRDDirectoryPaths, filepath.Join(strings.TrimSpace(string(dir)), "config/crd/standard"))
	}
	cfg, err := env.Start()
	check(t, err)
	defer func() { check(t, env.Stop()) }()
	cfg.QPS = 100
	cfg.Burst = 150
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	kube, err := kubernetes.NewForConfig(cfg)
	check(t, err)
	client, err := dynamic.NewForConfig(cfg)
	check(t, err)
	ns := []string{"red", "blue"}
	servers := map[string]*httptest.Server{}
	for _, name := range ns {
		_, err = kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: name}, metav1.CreateOptions{})
		check(t, err)
		op := Operator{Client: client, Namespace: name}
		go func() {
			if err := op.Run(ctx); err != nil && ctx.Err() == nil {
				t.Errorf("run %s: %v", name, err)
			}
		}()
		server := httptest.NewServer(API{Operator: op, Reviews: kube, Audience: audience, CostManagement: true})
		defer server.Close()
		servers[name] = server
	}
	sa, err := kube.CoreV1().ServiceAccounts("red").Create(ctx, &corev1.ServiceAccount{Name: "manager"}, metav1.CreateOptions{})
	check(t, err)
	token, err := kube.CoreV1().ServiceAccounts("red").CreateToken(ctx, sa.Name, &authn.TokenRequest{Spec: authn.TokenRequestSpec{Audiences: []string{audience}}}, metav1.CreateOptions{})
	check(t, err)
	call := func(ns, method, path, body, version string, status int) fields {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, servers[ns].URL+"/api/"+path, strings.NewReader(body))
		check(t, err)
		req.Header.Set("Authorization", "Bearer "+token.Status.Token)
		req.Header.Set("If-Match", version)
		res, err := http.DefaultClient.Do(req)
		check(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		check(t, err)
		if res.StatusCode != status {
			t.Fatalf("%s %s %s got %d want %d (%s)", ns, method, path, res.StatusCode, status, b)
		}
		var result fields
		if status == 200 {
			check(t, json.Unmarshal(b, &result))
		}
		return result
	}
	create := func(ns, kind, name, spec string) *object {
		t.Helper()
		obj := &object{}
		check(t, json.Unmarshal([]byte(`{"apiVersion":"enterprise.agentgateway.dev/v1alpha1","kind":"EnterpriseAgentgateway`+kinds[kind]+`","metadata":{"name":"`+name+`","namespace":"`+ns+`"},"spec":`+spec+`}`), obj))
		saved, err := client.Resource(resources[kind]).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
		check(t, err)
		return saved
	}
	permissions := []string{"get", "list", "create"}
	_, err = kube.RbacV1().Roles("red").Create(ctx, &rbac.Role{Name: "manager", Rules: []rbac.PolicyRule{
		{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"gateways", "httproutes"}, Verbs: []string{"list"}},
		{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaymodels", "agentgatewaybackends"}, Verbs: []string{"list"}},
		{APIGroups: []string{Group}, Resources: []string{"*"}, Verbs: permissions},
		{APIGroups: []string{Group}, Resources: []string{"*"}, Verbs: []string{"update", "delete"}, ResourceNames: []string{"design", "chat", "engineers", "git", "research"}}}}, metav1.CreateOptions{})
	check(t, err)
	_, err = kube.RbacV1().RoleBindings("red").Create(ctx, &rbac.RoleBinding{Name: "manager", Subjects: []rbac.Subject{{Kind: "ServiceAccount", Name: "manager", Namespace: "red"}}, RoleRef: rbac.RoleRef{Kind: "Role", APIGroup: rbac.GroupName, Name: "manager"}}, metav1.CreateOptions{})
	check(t, err)
	call("red", "GET", "policies", "", "", 403)
	const budget = `{"limit":{"unit":"Tokens","amount":120},"reserve":20,"window":{"unit":"Month","alignment":"Calendar","timeZone":"UTC"},"onBudgetExceeded":"Block"}`
	const policy = `{"roleBindingRef":"engineers","role":"developer","budgetRef":"shared"}`
	for _, n := range ns {
		create(n, "access", "manager", `{"subjects":[{"kind":"User","name":"system:serviceaccount:red:manager"}],"grants":[{"resource":"roles","verbs":["get","list","update","create","delete"]},{"resource":"policies","verbs":["get","list","update","create"]}]}`)
		spec := budget
		if n == "red" {
			spec = strings.Replace(budget, "{", `{"scope":"User",`, 1)
		}
		create(n, "budgets", "shared", spec)
	}
	call("blue", "GET", "policies", "", "", 403)
	call("red", "GET", "config/resources/traffic.gateway", "", "", 403)
	call("red", "GET", "config/resources/identity.apiKey", "", "", 403)
	call("red", "GET", "config/resources/llm.model", "", "", 403)
	for _, n := range ns {
		create(n, "access", "assets", `{"subjects":[{"kind":"User","name":"system:serviceaccount:red:manager"}],"grants":[{"resource":"inventory","verbs":["list"]}]}`)
	}
	call("blue", "GET", "config/resources/llm.model", "", "", 403)
	call("red", "GET", "config/resources/llm.model", "", "", 200)
	call("red", "GET", "config/resources/ui.policy", "", "", 403)
	call("red", "POST", "access/self", `{"spec":{}}`, "", 403)
	call("red", "POST", "policies/invalid", `{"spec":{"roleBindingRef":"blue/engineers","role":"developer"}}`, "", 400)
	call("red", "POST", "policies/invalid", `{"spec":{"namespace":"blue","roleBindingRef":"engineers","role":"developer"}}`, "", 400)
	hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("test-virtual-key")))
	role := `{"roles":["developer"],"subjects":[{"virtualKey":"alice","user":"staff","keyHash":"` + hash + `"}]}`
	if call("red", "GET", "roles/design?permissions", "", "", 200)["update"] != true || call("red", "GET", "roles/other?permissions", "", "", 200)["update"] != false {
		t.Fatal("resourceNames ignored")
	}
	for _, duplicate := range []string{role, strings.Replace(role, "alice", "bob", 1), strings.Replace(role, hash, "sha256:"+strings.Repeat("b", 64), 1)} {
		_, suffix, _ := strings.Cut(duplicate, `"subjects":[`)
		repeated := strings.TrimSuffix(role, "]}") + "," + suffix
		call("red", "POST", "roles/repeated", `{"spec":`+repeated+`}`, "", 400)
	}
	managed := create("red", "roles", "git", role)
	call("red", "DELETE", "roles/git", "", managed.GetResourceVersion(), 403)
	permissionsByKind := call("red", "GET", "session", "", "", 200)["permissions"].(fields)
	if permissionsByKind["budgets"] != nil || permissionsByKind["roles"] == nil {
		t.Fatal("session exposed the wrong resources")
	}
	call("red", "GET", "budgets", "", "", 403)
	create("blue", "roles", "engineers", strings.Replace(role, hash, "sha256:"+strings.Repeat("b", 64), 1))
	create("blue", "policies", "chat", policy)
	call("red", "POST", "policies/chat", `{"spec":`+policy+`}`, "", 200)
	reason := func(name string) string {
		obj, err := client.Resource(resources["policies"]).Namespace(name).Get(ctx, "chat", metav1.GetOptions{})
		if err != nil {
			return ""
		}
		cond, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		if len(cond) != 1 {
			return ""
		}
		return value(cond[0].(fields), "reason")
	}
	eventually(t, func() bool { return reason("red") == "MissingRoleBinding" && reason("blue") == "AwaitingAttachment" })
	binding := call("red", "POST", "roles/engineers", `{"spec":`+role+`}`, "", 200)
	eventually(t, func() bool { return reason("red") == "AwaitingAttachment" })
	nativePolicy := func(n string) *object {
		p, err := client.Resource(native).Namespace(n).Get(ctx, "agw-access-chat", metav1.GetOptions{})
		check(t, err)
		return p
	}
	var snapshots [][]*api.Policy
	translate := func(n string) string {
		t.Helper()
		p := nativePolicy(n)
		var typed agw.AgentgatewayPolicy
		check(t, runtime.DefaultUnstructuredConverter.FromUnstructured(p.Object, &typed))
		sec, err := kube.CoreV1().Secrets(n).Get(ctx, p.GetName(), metav1.GetOptions{})
		check(t, err)
		col := krt.NewStaticCollection[*corev1.Secret](nil, []*corev1.Secret{sec}, krt.WithName("enterprise-"+n), krt.WithStop(ctx.Done()))
		policies, err := plugins.TranslatePolicyToAgw(plugins.PolicyCtx{Krt: krt.TestingDummyContext{}, Collections: &plugins.AgwCollections{Secrets: col}, CredentialResolver: kubeutils.NewSecretCredentialResolver(col)}, &typed)
		check(t, err)
		if n == "red" {
			snapshots = append(snapshots, policies)
		}
		if len(policies) != 2 {
			t.Fatalf("missing xDS policy: %v", policies)
		}
		for _, pol := range policies {
			if auth := pol.GetTraffic().GetApiKeyAuth(); auth != nil {
				if len(auth.ApiKeys) == 0 {
					return ""
				}
				key := auth.ApiKeys[0]
				claims := key.Metadata.AsMap()["agwNative"].(fields)
				if n == "red" && claims["user"] != "staff" || n == "blue" && claims["user"] != nil {
					t.Fatal("unexpected budget user")
				}
				if claims["namespace"] != n || claims["budget"].(fields)["name"] != "shared" || key.Key != "" {
					t.Fatal("invalid xDS scope")
				}
				return key.KeyHash
			}
		}
		t.Fatal("missing API key policy")
		return ""
	}
	if translate("red") != hash || translate("blue") == hash {
		t.Fatal("credential scope mismatch")
	}
	// Feed the native controller's attachment condition back via its real status subresource.
	p := nativePolicy("red")
	setStatus := func(reason string, generation int64) {
		p = nativePolicy("red")
		cond := func(kind, reason string) fields {
			return fields{"type": kind, "status": "True", "reason": reason, "observedGeneration": generation, "lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "message": "test"}
		}
		p.Object["status"] = fields{"ancestors": []any{fields{
			"ancestorRef":    fields{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": "chat"},
			"controllerName": "agentgateway.dev/agentgateway",
			"conditions":     []any{cond("Attached", "Attached"), cond("Accepted", reason)},
		}}}
		_, err = client.Resource(native).Namespace("red").UpdateStatus(ctx, p, metav1.UpdateOptions{})
		check(t, err)
	}
	setStatus("Valid", p.GetGeneration())
	eventually(t, func() bool { return reason("red") == "Attached" })
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		for _, row := range []struct{ kind, apiKind, name, spec string }{
			{"traffic.gateway", "Gateway", "ingress", `{"gatewayClassName":"agentgateway","listeners":[{"name":"http","protocol":"HTTP","port":8080},{"name":"public","protocol":"HTTP","port":8081}]}`},
			{"traffic.route", "HTTPRoute", "chat", `{"parentRefs":[{"name":"ingress"}],"rules":[{"matches":[{"path":{"type":"PathPrefix","value":"/chat"},"headers":[{"name":"X-Tenant","value":"private-match"}]}],"backendRefs":[{"group":"agentgateway.dev","kind":"AgentgatewayBackend","name":"chat-provider","weight":80},{"group":"agentgateway.dev","kind":"AgentgatewayBackend","name":"fallback","weight":20}]}]}`},
			{"llm.provider", "AgentgatewayBackend", "chat-provider", `{"ai":{"provider":{"openai":{"model":"gpt-4o-mini"}}},"policies":{"auth":{"secretRef":{"name":"private-provider"}}}}`},
			{"llm.model", "AgentgatewayModel", "backend-only", `{"parentRefs":[{"name":"ingress"}],"visibility":"Internal","provider":"OpenAI","match":{"model":"internal-mini"}}`},
			{"llm.model", "AgentgatewayModel", "general", `{"parentRefs":[{"name":"ingress"}],"provider":"OpenAI","match":{"model":"gpt-*"}}`},
			{"llm.model", "AgentgatewayModel", "chat-mini", `{"parentRefs":[{"name":"ingress"}],"provider":"OpenAI","match":{"model":"gpt-4o-mini"}}`},
		} {
			gvr := inventory[row.kind]
			obj := &object{}
			check(t, json.Unmarshal([]byte(`{"apiVersion":"`+gvr.GroupVersion().String()+`","kind":"`+row.apiKind+`","metadata":{"annotations":{"hidden":"private-annotation"},"name":"`+row.name+`"},"spec":`+row.spec+`}`), obj))
			created, err := client.Resource(gvr).Namespace("red").Create(ctx, obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
			check(t, err)
			if row.kind == "traffic.route" || row.kind == "traffic.gateway" {
				cond := func(kind string) fields {
					return fields{"type": kind, "status": "True", "reason": kind, "observedGeneration": created.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "message": "private-diagnostic"}
				}
				if row.kind == "traffic.gateway" {
					created.Object["status"] = fields{"conditions": []any{cond("Accepted"), cond("Programmed")}, "addresses": []any{fields{"type": "IPAddress", "value": "192.0.2.15"}}}
				} else {
					created.Object["status"] = fields{"parents": []any{fields{"parentRef": fields{"name": "ingress"}, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{cond("Accepted"), cond("ResolvedRefs")}}}}
				}
				_, err = client.Resource(gvr).Namespace("red").UpdateStatus(ctx, created, metav1.UpdateOptions{})
				check(t, err)
			}
			body := fmt.Sprint(call("red", "GET", "config/resources/"+row.kind, "", "", 200))
			if strings.Contains(body, "private-") || !strings.Contains(body, row.name) {
				t.Fatalf("invalid projection: %s", body)
			}
		}
		create("red", "access", "finance", `{"subjects":[{"kind":"User","name":"system:serviceaccount:red:manager"}],"grants":[{"resource":"budgets","verbs":["get","list","create","delete"]},{"resource":"access","verbs":["get","list"]}]}`)
		api := API{Operator: Operator{Client: client, Namespace: "red"}, Reviews: kube, Audience: audience, CostManagement: true, Playground: "https://gateway.example.test"}
		dist := os.Getenv("AGW_UI_DIST")
		if dist == "" {
			dist = "../../../ui/dist"
		}
		off := api
		off.CostManagement = false
		req := httptest.NewRequest("GET", "/api/roles", nil)
		req.Header.Set("Authorization", "Bearer "+token.Status.Token)
		response := httptest.NewRecorder()
		off.ServeHTTP(response, req)
		if response.Code != 403 {
			t.Fatal("disabled virtual keys are accessible")
		}
		site := func(api API) string {
			ui, err := NewUI(os.DirFS(dist), api)
			check(t, err)
			// Emulate the authenticating ingress. The browser never sees the token.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+token.Status.Token)
				ui.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			return server.URL
		}
		cmd := exec.CommandContext(ctx, "node", "browser.cjs")
		cmd.Env = append(cmd.Environ(), "AGW_TEST_URL="+site(api), "AGW_COST_OFF_URL="+site(off))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("UI: %v %s", err, output)
		}
		t.Log("browser verified shared navigation, permissions, bindings, budgets and policies")
	}
	if os.Getenv("AGW_CONTRACTS") != "" {
		exerciseMonthly(t, Operator{Client: client, Namespace: "red"})
		p = nativePolicy("red")
	}
	setStatus("PartiallyValid", p.GetGeneration())
	eventually(t, func() bool { return reason("red") == "AwaitingAttachment" })
	setStatus("Valid", p.GetGeneration())
	eventually(t, func() bool { return reason("red") == "Attached" })
	setStatus("Valid", p.GetGeneration()-1)
	eventually(t, func() bool { return reason("red") == "AwaitingAttachment" })
	rv := binding["resourceVersion"].(string)
	changed := call("red", "PUT", "roles/engineers", `{"spec":`+strings.Replace(role, "developer", "reader", 1)+`}`, rv, 200)
	call("red", "DELETE", "roles/engineers", "", rv, 409)
	eventually(t, func() bool { return reason("red") == "RoleNotGranted" })
	if translate("red") != "" || translate("blue") == "" {
		t.Fatal("revocation crossed namespace or retained old key")
	}
	call("red", "DELETE", "roles/engineers", "", changed["resourceVersion"].(string), 200)
	eventually(t, func() bool { return reason("red") == "MissingRoleBinding" })
	// A GitOps takeover of a native policy must leave its Secret untouched.
	blue := nativePolicy("blue")
	blue.SetAnnotations(map[string]string{Group + "/gitops": "true"})
	_, err = client.Resource(native).Namespace("blue").Update(ctx, blue, metav1.UpdateOptions{})
	check(t, err)
	eventually(t, func() bool { return reason("blue") == "PolicyConflict" })
	check(t, client.Resource(resources["roles"]).Namespace("blue").Delete(ctx, "engineers", metav1.DeleteOptions{}))
	check(t, (Operator{Client: client, Namespace: "blue"}).reconcile(ctx))
	if translate("blue") == "" {
		t.Fatal("modified external credentials")
	}
	// If Secret deletion is blocked, a separate denial must still be published.
	call("red", "POST", "roles/engineers", `{"spec":`+role+`}`, "", 200)
	eventually(t, func() bool { return reason("red") == "AwaitingAttachment" })
	sec, err := kube.CoreV1().Secrets("red").Get(ctx, "agw-access-chat", metav1.GetOptions{})
	check(t, err)
	immutable := true
	sec.Immutable = &immutable
	_, err = kube.CoreV1().Secrets("red").Update(ctx, sec, metav1.UpdateOptions{})
	check(t, err)
	check(t, client.Resource(resources["roles"]).Namespace("red").Delete(ctx, "engineers", metav1.DeleteOptions{}))
	eventually(t, func() bool { return reason("red") == "CredentialConflict" })
	matches, _, _ := unstructured.NestedStringSlice(nativePolicy("red").Object, "spec", "traffic", "authorization", "policy", "matchExpressions")
	if len(matches) != 1 || matches[0] != "false" {
		t.Fatal("failed to revoke immutable credentials")
	}
	exerciseProxy(t, snapshots[0], snapshots[1], true)
}

func TestSharedUI(t *testing.T) {
	ui, err := NewUI(fstest.MapFS{"index.html": {Data: []byte("<head><script></script></head>")}}, API{})
	check(t, err)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/ui/access/api-keys", 200}, {"GET", "/app.js", 404},
		{"GET", "/api/session", 403}, {"POST", "/api/roles/test", 403},
	} {
		res := httptest.NewRecorder()
		ui.ServeHTTP(res, httptest.NewRequest(tc.method, tc.path, nil))
		if res.Code != tc.status {
			t.Errorf("%s: %d", tc.path, res.Code)
		}
		if tc.status == 200 && !strings.Contains(res.Body.String(), `<base href="/ui/">`) {
			t.Error("missing shared UI base")
		}
	}
}

func TestPlaygroundOrigin(t *testing.T) {
	for _, bad := range []string{"http://example.test", "https://*.example.test", "https://example.test/", "https://example.test:65536", "https://example.test;", "https://user@example.test"} {
		if _, err := NewUI(fstest.MapFS{"index.html": {}}, API{Playground: bad}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
