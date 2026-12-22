package enterprise

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestDimensionConfig(t *testing.T) {
	ctx := t.Context()
	issuer, id := testIdentity(t)
	id.controllerNamespace = systemNS
	id.namespaces = []string{metav1.NamespaceAll}
	api := API{Operator: Operator{Client: contractCluster(t), Namespace: "team-a"}, Identity: id, CostManagement: true}
	const path = "/api/config/dimensions"
	const original = `{"hierarchy":[{"id":"user","expression":"jwt.sub"}],"attributes":[{"id":"virtualKey","expression":"apiKey.id"}]}`
	const updated = `{"hierarchy":[{"id":"user","expression":"jwt.sub"}],"attributes":[{"id":"virtualKey","expression":"apiKey.id"},{"id":"costCenter","expression":"coalesce(jwt.costCenter, request.headers['x-cost-center'])"}]}`
	const removed = `{"hierarchy":[{"id":"user","expression":"jwt.sub"}],"attributes":[]}`
	client := api.Client.Resource(configMaps).Namespace(systemNS)
	o, err := client.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: original, "extra": "unrelated"}}}, metav1.CreateOptions{})
	check(t, err)
	rv := o.GetResourceVersion()
	call := func(group, method, body, version, query string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path+query, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"Groups": []string{group}}))
		if version != "" {
			req.Header.Set("If-Match", version)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "unrelated")
		return w.Body.String()
	}
	require.Contains(t, call("readers", "GET", "", "", "", 200), `"editable":false`)
	call("readers", "PUT", updated, rv, "", 403)
	call("writers", "PUT", updated, "", "", 428)
	call("writers", "PUT", strings.ReplaceAll(updated, "jwt.sub", "jwt."), rv, "", 422)
	call("writers", "PUT", strings.ReplaceAll(updated, "costCenter", "user"), rv, "", 422)
	call("writers", "PUT", `{"attributes":[],"attributes":[]}`, rv, "", 400)
	api.DisableCostWrites = true
	call("admins", "PUT", updated, rv, "", 403)
	api.DisableCostWrites = false
	call("writers", "PUT", updated, rv, "?dryRun=All", 200)
	require.NotContains(t, call("readers", "GET", "", "", "", 200), "costCenter")
	call("writers", "PUT", updated, rv, "", 200)
	call("writers", "PUT", updated, rv, "", 412)
	obj, err := client.Get(ctx, dimensions.Name, metav1.GetOptions{})
	check(t, err)
	require.Equal(t, "unrelated", value(obj.Object, "data", "extra"))
	require.Contains(t, value(obj.Object, "data", dimensions.Key), "costCenter")
	rv = obj.GetResourceVersion()
	id.namespaces = []string{systemNS}
	call("writers", "PUT", removed, rv, "", 403)
	id.namespaces = []string{metav1.NamespaceAll}
	budget := contractSample(t, "budget")
	budget.SetNamespace("team-b")
	_, err = api.Client.Resource(enterpriseBudgets).Namespace("team-b").Create(ctx, budget, metav1.CreateOptions{})
	check(t, err)
	require.NotContains(t, call("writers", "PUT", removed, rv, "", 409), "team-b")
	binding := contractSample(t, "role")
	objects(binding.Object["spec"].(fields), "subjects")[0]["dimensions"] = fields{"costCenter": []any{"cloud"}}
	bindings := api.Client.Resource(trafficBindings)
	_, err = bindings.Create(ctx, binding, metav1.CreateOptions{})
	check(t, err)
	call("writers", "PUT", original, rv, "", 409)
	check(t, bindings.Delete(ctx, binding.GetName(), metav1.DeleteOptions{}))
	policy := contractSample(t, "finops")
	grant := objects(policy.Object["spec"].(fields), "grants")[0]
	grant["constraints"] = []any{fields{"all": []any{fields{"attribute": "subject.costCenter", "values": []any{"cloud"}}}}}
	policies := api.Client.Resource(managementPolicies).Namespace(systemNS)
	_, err = policies.Create(ctx, policy, metav1.CreateOptions{})
	check(t, err)
	call("writers", "PUT", original, rv, "", 409)
	check(t, policies.Delete(ctx, policy.GetName(), metav1.DeleteOptions{}))
	call("writers", "PUT", original, rv, "", 200)
	api.CostManagement = false
	call("admins", "GET", "", "", "", 403)
}

func dimensionBrowserFixture(t *testing.T) (*testIssuer, API) {
	t.Helper()
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	issuer, id := testIdentity(t)
	id.controllerNamespace = systemNS
	id.cluster = "local"
	id.namespaces = []string{metav1.NamespaceAll}
	api := API{Operator: Operator{Client: contractCluster(t), Namespace: "team-a"}, Identity: id, CostManagement: true}
	const raw = `hierarchy:
- id: group
  expression: coalesce(jwt.group, apiKey.group)
  displayName: Group
- id: user
  expression: coalesce(apiKey.user, jwt.sub)
  displayName: User
attributes:
- id: modelFamily
  expression: request.headers["x-model-family"]
  displayName: Model Family
- id: virtualKey
  expression: apiKey.id
  displayName: Virtual Key
`
	_, err := api.Client.Resource(configMaps).Namespace(systemNS).Create(t.Context(), &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: raw}}}, metav1.CreateOptions{})
	check(t, err)
	budget := contractSample(t, "budget")
	budget.SetLabels(map[string]string{managedBy: uiOwner})
	_, err = api.Client.Resource(enterpriseBudgets).Namespace(systemNS).Create(t.Context(), budget, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	return issuer, api
}

func TestDimensionsBrowser(t *testing.T) {
	issuer, api := dimensionBrowserFixture(t)
	origin := func(role string) string { return bearerUI(t, api, issuer.sign(fields{"Groups": []string{role}})) }
	out, err := exec.CommandContext(t.Context(), "node", "dimensions.cjs", origin("writers"), origin("readers")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestCoarseBrowser(t *testing.T) {
	issuer, api := dimensionBrowserFixture(t)
	api.Namespace = systemNS
	ctx := t.Context()
	// An accepted wildcard policy must have no effect in coarse mode.
	policies := api.namespaced(managementPolicies)
	_, err := policies.Create(ctx, contractSample(t, "admins"), metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	check(t, api.reconcileGrants(ctx))
	policy, err := policies.Get(ctx, "admins", metav1.GetOptions{})
	check(t, err)
	status, err := statusOf(policy)
	check(t, err)
	require.True(t, meta.IsStatusConditionTrue(status.Conditions, "Accepted"))
	ui, err := NewUI(os.DirFS(os.Getenv("AGW_UI_DIST")), api)
	check(t, err)
	server := httptest.NewServer(ui)
	defer server.Close()
	headers := fields{}
	for _, role := range []string{"readers", "writers", "admins"} {
		headers[role] = fields{"Authorization": "Bearer " + issuer.sign(fields{"preferred_username": "alice", "Groups": []string{role, "platform-admins"}})}
	}
	data, err := json.Marshal(fields{"origin": server.URL, "headers": headers})
	check(t, err)
	cmd := exec.CommandContext(ctx, "node", "coarse.cjs")
	cmd.Stdin = strings.NewReader(string(data))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
