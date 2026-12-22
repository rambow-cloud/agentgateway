package enterprise

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func contractSample(t *testing.T, name string) *object {
	t.Helper()
	data, err := os.ReadFile("../../../deploy/enterprise/contracts/samples/" + name + ".yaml")
	check(t, err)
	p := &object{}
	check(t, yaml.Unmarshal(data, p))
	return p
}

func TestPolicyCatalog(t *testing.T) {
	for _, name := range []string{"rbac", "finops", "admins"} {
		_, err := parsePolicy(contractSample(t, name))
		check(t, err)
	}
	for _, bad := range []fields{
		{"accessLevel": "manage"},
		{"resource": allResources},
		{"resource": tracePayloads},
		{"resource": "agentgateway:unknown"},
		{"resource": budgetEntries, "accessLevel": "manage"},
		{"constraints": []any{}},
		{"constraints": []any{fields{"all": []any{}}}},
		{"resource": budgets, "constraints": []any{fields{"all": []any{fields{"attribute": "subject.team", "values": []any{"*"}}}}}},
	} {
		p := contractSample(t, "rbac")
		g := p.Object["spec"].(fields)["grants"].([]any)[0].(fields)
		for k, v := range bad {
			g[k] = v
		}
		if _, err := parsePolicy(p); err == nil {
			t.Fatalf("accepted invalid grant %v", bad)
		}
	}
	p := contractSample(t, "finops")
	g := p.Object["spec"].(fields)["grants"].([]any)
	g[1].(fields)["name"] = g[0].(fields)["name"]
	if _, err := parsePolicy(p); err == nil {
		t.Fatal("accepted duplicate grant names")
	}
}

func TestPolicyConjunction(t *testing.T) {
	selectors := []conjunction{{All: []condition{{"user", []string{"A", "B"}}, {"groups", []string{"ops", "it"}}}}, {All: []condition{{"user", []string{"root"}}}}}
	for _, tc := range []struct {
		user   string
		groups []string
		ok     bool
	}{
		{"A", []string{"dev", "it"}, true}, {"root", nil, true}, {"a", []string{"it"}, false}, {"B", nil, false}, {"other", []string{"ops"}, false},
	} {
		if matchAny(selectors, map[string][]string{"user": {tc.user}, "groups": tc.groups}) != tc.ok {
			t.Fatal(tc)
		}
	}
}

func contractCluster(t *testing.T) dynamic.Interface {
	t.Helper()
	client, _ := contractServer(t)
	return client
}

func contractServer(t *testing.T) (dynamic.Interface, *rest.Config) {
	t.Helper()
	root := os.Getenv("AGW_CONTRACTS")
	if root == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("provide the verified CRDs and envtest binaries")
	}
	dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	check(t, err)
	isolated := false
	env := envtest.Environment{UseExistingCluster: &isolated, CRDDirectoryPaths: []string{filepath.Join(root, "crds"), filepath.Join(strings.TrimSpace(string(dir)), "config/crd/standard")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	check(t, err)
	t.Cleanup(func() { check(t, env.Stop()) })
	ctx := t.Context()
	cfg.QPS, cfg.Burst = 100, 150
	client, err := dynamic.NewForConfig(cfg)
	check(t, err)
	kube, err := kubernetes.NewForConfig(cfg)
	check(t, err)
	for _, ns := range []string{"agentgateway-system", "team-a", "team-b"} {
		_, err := kube.CoreV1().Namespaces().Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		check(t, err)
	}
	return client, cfg
}
func TestPolicyStatusAndRevocation(t *testing.T) {
	ctx := t.Context()
	client := contractCluster(t)
	var err error
	op := Operator{Client: client, Namespace: "agentgateway-system"}
	policies := op.namespaced(managementPolicies)
	for _, name := range []string{"rbac", "finops", "admins"} {
		_, err := policies.Create(ctx, contractSample(t, name), metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	check(t, op.reconcileGrants(ctx))
	current := func(name string, want metav1.ConditionStatus) *object {
		t.Helper()
		p, err := policies.Get(ctx, name, metav1.GetOptions{})
		check(t, err)
		status, err := statusOf(p)
		check(t, err)
		c := meta.FindStatusCondition(status.Conditions, "Accepted")
		if c == nil || c.Status != want || c.ObservedGeneration != p.GetGeneration() || status.ObservedGeneration != p.GetGeneration() {
			t.Fatal(name, status)
		}
		return p
	}
	current("finops", metav1.ConditionTrue)
	p := current("team-a-routes", metav1.ConditionTrue)
	check(t, op.reconcileGrants(ctx))
	if current("team-a-routes", metav1.ConditionTrue).GetResourceVersion() != p.GetResourceVersion() {
		t.Fatal("updated unchanged status")
	}
	api := API{Operator: Operator{Client: client, Namespace: "team-a"}, Identity: &Identity{fine: true, cluster: "mgmt-cluster", namespaces: []string{op.Namespace, "team-a", "team-b"}}}
	caller := subject{user: "alice", groups: []string{"team-a", "finops"}, roles: []string{"global.Admin"}}
	gs, err := api.grantsFor(ctx, caller)
	check(t, err)
	if !gs.permits(budgets, "manage", nil) || !gs.permits(budgetEntries, "view", nil) || gs.permits(virtualKeys, "manage", nil) {
		t.Fatal("incorrect union")
	}
	for _, ns := range []string{"team-a", "team-b"} {
		obj := &object{Object: fields{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "metadata": fields{"name": "orders", "namespace": ns}, "spec": fields{}}}
		_, err := client.Resource(inventory["traffic.route"]).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{})
		check(t, err)
	}
	visible := func(ctx context.Context, ns string, s subject) bool {
		t.Helper()

		w := httptest.NewRecorder()
		api.listConfig(ctx, w, "traffic.route", ns, api.managementAccess(ctx, s))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		return strings.Contains(w.Body.String(), "orders")
	}
	if !visible(ctx, "team-a", caller) || visible(ctx, "team-b", caller) || visible(ctx, "team-a", subject{user: "alice", roles: caller.roles}) {
		t.Fatal("route filter")
	}
	grants, _, err := unstructured.NestedSlice(p.Object, "spec", "grants")
	check(t, err)
	constraints := grants[0].(fields)["constraints"].([]any)[0].(fields)
	constraints["all"] = append(constraints["all"].([]any), fields{"attribute": "name", "values": []any{"orders"}}, fields{"attribute": "cluster", "values": []any{"mgmt-cluster"}})
	check(t, unstructured.SetNestedSlice(p.Object, grants, "spec", "grants"))
	_, err = policies.Update(ctx, p, metav1.UpdateOptions{})
	check(t, err)
	if visible(ctx, "team-a", caller) {
		t.Fatal("stale generation authorized")
	}
	check(t, op.reconcileGrants(ctx))
	p = current("team-a-routes", metav1.ConditionTrue)
	allowed := api.managementAccess(ctx, caller)
	if !allowed("traffic.route", "get", "team-a/orders") || allowed("traffic.route", "get", "team-a/private") {
		t.Fatal("name constraint")
	}
	api.Identity.cluster = "remote"
	if visible(ctx, "team-a", caller) {
		t.Fatal("cluster constraint")
	}
	var browser *exec.Cmd
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		issuer, id := testIdentity(t)
		id.fine, id.namespaces, id.cluster = true, api.Identity.namespaces, "mgmt-cluster"
		api.Identity = id
		obj := &object{Object: fields{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "metadata": fields{"name": "private", "namespace": "team-a"}, "spec": fields{}}}
		_, err = client.Resource(inventory["traffic.route"]).Namespace("team-a").Create(ctx, obj, metav1.CreateOptions{})
		check(t, err)
		token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"team-a", "admins"}})
		browser = exec.CommandContext(ctx, "node", "route-access.cjs", bearerUI(t, api, token))
		browser.Stderr = os.Stderr
		ready, err := browser.StdoutPipe()
		check(t, err)
		check(t, browser.Start())
		// Wait for the browser to render the authorized row before revoking it.
		line, err := bufio.NewReader(ready).ReadString('\n')
		if err != nil || line != "revoke\n" {
			t.Fatalf("browser failed before revocation: %v", browser.Wait())
		}
	}
	grants[0].(fields)["accessLevel"] = "manage"
	check(t, unstructured.SetNestedSlice(p.Object, grants, "spec", "grants"))
	_, err = policies.Update(ctx, p, metav1.UpdateOptions{})
	check(t, err)
	check(t, op.reconcileGrants(ctx))
	current("team-a-routes", metav1.ConditionFalse)
	if browser != nil {
		check(t, browser.Wait())
	}
	check(t, policies.Delete(ctx, "finops", metav1.DeleteOptions{}))
	gs, err = api.grantsFor(ctx, caller)
	check(t, err)
	if len(gs) != 0 {
		t.Fatal("deleted or invalid grants still active")
	}

	// A policy in another watched namespace can grant access to both routes.
	bg, stop := context.WithCancel(ctx)
	defer stop()
	api.Identity.cluster = "mgmt-cluster"
	api.Identity.namespaces = []string{metav1.NamespaceAll}
	check(t, api.Identity.StartPolicyWatches(bg, op))
	elevated := contractSample(t, "admins")
	elevated.SetNamespace("team-b")
	elevated.Object["spec"].(fields)["principals"] = contractSample(t, "rbac").Object["spec"].(fields)["principals"]
	_, err = client.Resource(managementPolicies).Namespace("team-b").Create(ctx, elevated, metav1.CreateOptions{})
	check(t, err)
	eventually(t, func() bool {
		gs, err := api.grantsFor(ctx, caller)
		return err == nil && gs.permits(httpRoutes, "view", nil)
	})
	query := func(ns string, code int) []fields {
		t.Helper()
		response := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/config/resources/traffic.route?namespace="+url.QueryEscape(ns), nil)
		require.True(t, api.console(ctx, response, req, caller.user, api.managementAccess(ctx, caller)))
		if response.Code != code {
			t.Fatal(ns, response.Code, response.Body)
		}
		if code != 200 {
			return nil
		}
		var result struct{ Resources []fields }
		check(t, json.Unmarshal(response.Body.Bytes(), &result))
		return result.Resources
	}
	ids := map[string]any{}
	for _, row := range query("", 200) {
		if row["id"] != "orders" {
			continue
		}
		if row["cluster"] != "mgmt-cluster" || row["resourceKind"] != "HTTPRoute" || row["apiVersion"] != "gateway.networking.k8s.io/v1" {
			t.Fatal(row)
		}
		ids[row["namespace"].(string)] = row["uid"]
	}
	if len(ids) != 2 || ids["team-a"] == ids["team-b"] {
		t.Fatal(ids)
	}
	// Routes are read-only in the console. Change just one via the Gateway API,
	// then compare both the aggregate and namespace-filtered projections.
	before := query("team-b", 200)
	require.Len(t, before, 1)
	require.Equal(t, ids["team-b"], before[0]["uid"])
	routes := client.Resource(inventory["traffic.route"]).Namespace("team-a")
	route, err := routes.Get(ctx, "orders", metav1.GetOptions{})
	check(t, err)
	require.Equal(t, ids["team-a"], string(route.GetUID()))
	check(t, unstructured.SetNestedStringSlice(route.Object, []string{"orders.example.test"}, "spec", "hostnames"))
	_, err = routes.Update(ctx, route, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	require.Equal(t, before, query("team-b", 200))
	teamA := query("team-a", 200)
	require.ElementsMatch(t, query("", 200), append(teamA, before...))
	var hosts any
	for _, row := range teamA {
		if row["uid"] == ids["team-a"] {
			hosts = row["value"].(fields)["hostnames"]
		}
	}
	require.Equal(t, []any{"orders.example.test"}, hosts)
	query("team-a/../team-b", 403)
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		issuer, id := testIdentity(t)
		id.fine, id.cluster, id.namespaces = true, api.Identity.cluster, api.Identity.namespaces
		copy := api
		copy.Identity = id
		site := func(group string) string {
			return bearerUI(t, copy, issuer.sign(fields{"preferred_username": "alice", "Groups": []string{group, "admins"}}))
		}
		if output, err := exec.CommandContext(ctx, "node", "route-access.cjs", site("team-a"), site("team-b")).CombinedOutput(); err != nil {
			t.Fatalf("route filters: %v %s", err, output)
		}
	}
	stop()
	api.Identity.namespaces = []string{op.Namespace, "team-a"}
	query("team-b", 403)
	if rows := query("", 200); len(rows) != 0 {
		t.Fatalf("out-of-scope policy still granted: %v", rows)
	}
}

func TestWatchNamespaces(t *testing.T) {
	for _, bad := range []string{"a,", ",b", "a,,b", "a,b/c", "*", "MixedCase"} {
		if _, err := watchNamespaces(bad, "local"); err == nil {
			t.Fatal(bad)
		}
	}
	for raw, want := range map[string][]string{"": {metav1.NamespaceAll}, "a,b,a": {"a", "b", "local"}, "local,a": {"local", "a"}} {
		got, err := watchNamespaces(raw, "local")
		if err != nil || !slices.Equal(got, want) {
			t.Fatal(raw, got, err)
		}
	}
}
