package enterprise

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

const systemNS = "agentgateway-system"

func discoveryObject(kind, ns, name string, spec fields) *object {
	o := &object{Object: fields{"apiVersion": gatewayGroup + "/v1", "kind": kind, "metadata": fields{"name": name}, "spec": spec}}
	if ns != "" {
		o.SetNamespace(ns)
	}
	return o
}

func discoveryFixture(t *testing.T) budgetInputs {
	class := discoveryObject("GatewayClass", "", "agent", fields{"controllerName": gatewayController})
	gw := discoveryObject("Gateway", systemNS, "proxy", fields{"gatewayClassName": "agent", "listeners": []any{fields{"name": "public", "port": int64(80), "protocol": "HTTP"}}})
	gw.SetLabels(map[string]string{"env": "prod"})
	parent := fields{"name": "proxy", "sectionName": "public"}
	route := discoveryObject("HTTPRoute", systemNS, "httpbun", fields{"parentRefs": []any{parent}, "rules": []any{fields{"name": "chat"}}})
	route.SetGeneration(3)
	route.Object["status"] = fields{"parents": []any{fields{"controllerName": gatewayController, "parentRef": parent, "conditions": []any{fields{"type": "Accepted", "observedGeneration": int64(3), "status": "True"}}}}}
	policy := contractSample(t, "policy")
	in := budgetInputs{classes: []*object{class}, gateways: []*object{gw}, routes: []*object{route}, policies: []*object{policy}}
	for _, ns := range []string{systemNS, "team-a", "team-b"} {
		namespace := discoveryObject("Namespace", "", ns, nil)
		if ns != systemNS {
			namespace.SetLabels(map[string]string{"discover": "on", "team": ns})
		}
		budget := contractSample(t, "budget")
		budget.SetNamespace(ns)
		in.namespaces = append(in.namespaces, namespace)
		in.budgets = append(in.budgets, budget)
	}
	return in
}

func TestBudgetDiscoveryNamespaces(t *testing.T) {
	in := discoveryFixture(t)
	policy := in.policies[0]
	config := policy.Object["spec"].(fields)["traffic"].(fields)["entBudgetEnforcement"].(fields)
	read := func() *enforcement { return in.build().policies[identityOf(policy)] }
	checkFound := func(indices ...int) {
		t.Helper()
		expected := sets.New[types.NamespacedName]()
		for _, i := range indices {
			expected.Insert(identityOf(in.budgets[i]))
		}
		e := read()
		require.Empty(t, e.problems)
		require.Equal(t, expected, e.budgets)
	}
	checkFound(0)
	require.False(t, read().blockUnmatched)
	config["onNoMatchingBudget"] = "Block"
	ns := fields{"from": "Same"}
	config["discovery"] = fields{"namespaces": ns}
	checkFound(0)
	require.True(t, read().blockUnmatched)
	ns["from"] = "All"
	checkFound(0, 1, 2)
	ns["from"] = "Selector"
	require.NotEmpty(t, read().problems)
	require.Empty(t, read().budgets)
	expression := fields{"key": "team", "operator": "In", "values": []any{"team-a"}}
	ns["selector"] = fields{"matchLabels": fields{"discover": "on"}, "matchExpressions": []any{expression}}
	checkFound(1)
	in.namespaces[1].SetLabels(nil)
	checkFound()
	in.namespaces[0].SetLabels(map[string]string{"team": "team-a", "discover": "on"})
	checkFound(0)
	expression["operator"] = "Unknown"
	require.NotEmpty(t, read().problems)
	require.Empty(t, read().budgets)
}

func TestBudgetDiscoveryAttachments(t *testing.T) {
	in := discoveryFixture(t)
	p := in.policies[0]
	g := p.DeepCopy()
	g.SetName("gateway")
	spec := g.Object["spec"].(fields)
	delete(spec, "targetRefs")
	selector := fields{"kind": "Gateway", "group": gatewayGroup, "matchLabels": fields{"env": "prod"}, "sectionName": "public"}
	spec["targetSelectors"] = []any{selector}
	in.policies = append(in.policies, g)
	route := targetKey{"HTTPRoute", systemNS, "httpbun", "", 0}
	gw := targetKey{"Gateway", systemNS, "proxy", "public", 0}
	idx := in.build()
	require.Equal(t, sets.New(identityOf(p)), idx.targets[route])
	require.Equal(t, sets.New(identityOf(g)), idx.targets[gw])
	duplicate := g.DeepCopy()
	duplicate.SetName("second")
	in.policies = append(in.policies, duplicate)
	require.Len(t, in.build().targets[gw], 2)
	in.policies = in.policies[:2]
	in.routes[0].SetGeneration(4)
	require.Nil(t, in.build().targets[route])
	require.Len(t, in.build().targets[gw], 1)
	in.routes[0].SetGeneration(3)
	in.routes[0].SetNamespace("team-b")
	require.Nil(t, in.build().targets[route])
	in.policies = []*object{g}
	for _, k := range []string{"sectionName", "kind", "group", "namespace", "matchLabels", "port"} {
		orig, ok := selector[k]
		selector[k] = "invalid"
		require.Empty(t, in.build().targets, k)
		if ok {
			selector[k] = orig
		} else {
			delete(selector, k)
		}
	}
	delete(selector, "sectionName")
	selector["port"] = int64(81)
	require.Empty(t, in.build().targets)
	selector["port"] = int64(80)
	require.Len(t, in.build().targets[targetKey{"Gateway", systemNS, "proxy", "", 80}], 1)
	in.classes[0].Object["spec"].(fields)["controllerName"] = "example.org/other"
	require.Empty(t, in.build().targets)
	delete(spec["traffic"].(fields), "entBudgetEnforcement")
	require.Empty(t, in.build().policies)
}

func TestBudgetDiscoveryWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := contractCluster(t)
	op := Operator{Client: client, Namespace: systemNS}
	in := discoveryFixture(t)
	_, err := client.Resource(gatewayClasses).Create(ctx, in.classes[0], metav1.CreateOptions{})
	check(t, err)
	gateways := op.namespaced(inventory["traffic.gateway"])
	gw, err := gateways.Create(ctx, in.gateways[0], metav1.CreateOptions{})
	check(t, err)
	policies := op.namespaced(enterprisePolicies)
	p := in.policies[0]
	spec := p.Object["spec"].(fields)
	spec["targetRefs"] = []any{fields{"kind": "Gateway", "name": "proxy", "group": gatewayGroup}}
	_, err = policies.Create(ctx, p, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- op.RunBudgetController(ctx) }()
	current := func(name, attached string) *object {
		t.Helper()
		var o *object
		require.Eventually(t, func() bool {
			o, err = policies.Get(ctx, p.GetName(), metav1.GetOptions{})
			if err != nil {
				return false
			}
			status, _ := o.Object["status"].(fields)
			a := objects(status, "ancestors")
			if name == "" {
				return len(a) == 0
			}
			return len(a) == 1 && value(a[0], "ancestorRef", "name") == name && observed(a[0], o.GetGeneration())["Attached"] == attached
		}, 15*time.Second, 100*time.Millisecond)
		return o
	}
	o := current("proxy", "True")
	require.Nil(t, attachmentStatus(o, inWithPolicy(in, o)))
	issuer, id := testIdentity(t)
	id.namespaces = []string{systemNS, "team-a"}
	id.cluster = "local"
	a := API{Operator: op, Identity: id, CostManagement: true}
	options := func(group string, code int) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/config/budget-namespaces", nil)
		req.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"Groups": []string{group}}))
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	verify := func(system, team bool) {
		t.Helper()
		require.JSONEq(t, fmt.Sprintf(`{"cluster":"local","partial":false,"namespaces":[{"name":"agentgateway-system","covered":%t},{"name":"team-a","covered":%t}]}`, system, team), options("writers", 200))
	}
	verify(true, false)
	require.JSONEq(t, `{"cluster":"local","partial":false,"namespaces":[]}`, options("readers", 200))
	a.DisableCostWrites = true
	options("writers", 403)
	a.DisableCostWrites = false
	o.Object["spec"].(fields)["traffic"].(fields)["entBudgetEnforcement"] = fields{"discovery": fields{"namespaces": fields{"from": "Selector", "selector": fields{"matchLabels": fields{"kubernetes.io/metadata.name": "team-a"}}}}}
	updated, err := policies.Update(ctx, o, metav1.UpdateOptions{})
	check(t, err)
	require.False(t, attachedBudgetPolicy(updated), "stale generation")
	current("proxy", "True")
	verify(false, true)
	id.namespaces = []string{"team-a"}
	require.JSONEq(t, `{"cluster":"local","partial":false,"namespaces":[{"name":"team-a","covered":false}]}`, options("writers", 200))
	id.namespaces = []string{systemNS, "team-a"}
	check(t, gateways.Delete(ctx, gw.GetName(), metav1.DeleteOptions{}))
	o = current("StatusSummary", "False")
	verify(false, false)
	delete(o.Object["spec"].(fields)["traffic"].(fields), "entBudgetEnforcement")
	_, err = policies.Update(ctx, o, metav1.UpdateOptions{})
	check(t, err)
	current("", "")
	cancel()
	require.NoError(t, <-done)
}

func inWithPolicy(in budgetInputs, p *object) *enforcement {
	in.policies = []*object{p}
	return in.build().policies[identityOf(p)]
}

func TestBudgetDiscoveryPartialAndTruncated(t *testing.T) {
	in := discoveryFixture(t)
	p := in.policies[0]
	spec := p.Object["spec"].(fields)
	delete(spec, "targetRefs")
	spec["targetSelectors"] = []any{fields{"group": gatewayGroup, "kind": "Gateway", "matchLabels": fields{"env": "prod"}, "sectionName": "public"}}
	other := fields{"controllerName": "example.org/other", "ancestorRef": fields{"name": "other"}}
	p.Object["status"] = fields{"ancestors": []any{other}}
	broken := in.gateways[0].DeepCopy()
	broken.SetName("broken")
	broken.Object["spec"].(fields)["listeners"] = []any{}
	in.gateways = append(in.gateways, broken)
	get := func() []fields {
		entry := in.build().policies[identityOf(p)]
		next := attachmentStatus(p, entry)
		require.NotNil(t, next)
		require.Nil(t, attachmentStatus(next, entry))
		a := objects(next.Object["status"].(fields), "ancestors")
		require.Equal(t, other, a[0])
		return a
	}
	a := get()
	require.Len(t, a, 3)
	require.Equal(t, "True", observed(a[1], 0)["Attached"])
	require.Equal(t, "Pending", observed(a[2], 0)["AttachedReason"])
	in.gateways = in.gateways[:1]
	for i := 0; i < 16; i++ {
		g := in.gateways[0].DeepCopy()
		g.SetName(fmt.Sprintf("proxy-%02d", i))
		in.gateways = append(in.gateways, g)
	}
	a = get()
	require.Len(t, a, 16)
	summary := objects(a[15], "conditions")
	require.Len(t, summary, 1)
	require.Equal(t, "StatusSummarized", summary[0]["type"])
	require.Equal(t, "True", summary[0]["status"])
	require.Equal(t, "3 AncestorRefs ignored due to max status size", summary[0]["message"])
}
