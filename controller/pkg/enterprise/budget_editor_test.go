package enterprise

import (
	"os"
	"os/exec"
	"testing"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBudgetEditorBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	ctx := t.Context()
	issuer, id := testIdentity(t)
	id.controllerNamespace = systemNS
	id.cluster = "mgmt-cluster"
	id.namespaces = []string{systemNS, "team-a"}
	api := API{Operator: Operator{Client: contractCluster(t), Namespace: systemNS}, Identity: id, CostManagement: true}
	const raw = "hierarchy: [{id: user, expression: jwt.sub}]\nattributes: [{id: virtualKey, expression: apiKey.id, displayName: Virtual Key}, {id: costCenter, expression: jwt.costCenter}]"
	_, err := api.namespaced(configMaps).Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: raw}}}, metav1.CreateOptions{})
	check(t, err)
	policies := api.namespaced(enterprisePolicies)
	in := discoveryFixture(t)
	p, err := policies.Create(ctx, in.policies[0], metav1.CreateOptions{})
	check(t, err)
	_, err = policies.UpdateStatus(ctx, attachmentStatus(p, inWithPolicy(in, p)), metav1.UpdateOptions{})
	check(t, err)
	origin := func(role string) string { return bearerUI(t, api, issuer.sign(fields{"Groups": []string{role}})) }
	_, err = api.namespaced(managementPolicies).Create(ctx, contractSample(t, "finops"), metav1.CreateOptions{})
	check(t, err)
	check(t, api.reconcileGrants(ctx))
	fine := *id
	fine.fine = true
	scoped := api
	scoped.Identity = &fine
	role := func(name string) string { return bearerUI(t, scoped, issuer.sign(fields{"Groups": []string{name}})) }
	out, err := exec.CommandContext(ctx, "node", "budget-editor.cjs", origin("writers"), origin("readers"), role("finops"), role("none")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
