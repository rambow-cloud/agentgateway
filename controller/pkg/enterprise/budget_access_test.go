package enterprise

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBudgetVisibility(t *testing.T) {
	s := subject{user: "alice", groups: []string{"finance"}, roles: []string{"global.Admin"}}
	for _, sub := range []fields{{"group": "finance"}, {"user": "alice"}, {"user": "alice", "group": "finance", "team": "other"}} {
		require.True(t, s.matchesBudget(sub))
	}
	for _, sub := range []fields{nil, {}, {"user": "*"}, {"group": "Finance"}, {"user": "alice", "group": "other"}, {"user": "bob", "group": "finance"}, {"team": "finance"}} {
		require.False(t, s.matchesBudget(sub))
	}
	o := contractSample(t, "budget")
	o.SetLabels(map[string]string{managedBy: uiOwner})
	entries := objects(o.Object["spec"].(fields), "budgets")
	entries[0]["subject"] = fields{"team": "red", "user": "bob"}
	entries[1]["subject"] = fields{"team": "blue", "user": "eve"}
	b := budgetAccess{caller: s, fine: true, writes: true}
	require.Nil(t, b.project(o))
	// A budget grant alone cannot disclose an entry. Neither grant may
	// combine facts across siblings to meet a single conjunction.
	b.grants = grants{{Resource: budgets, Access: "manage"}}
	require.Nil(t, b.project(o))
	b.grants = append(b.grants, grant{Resource: budgetEntries, Access: "view", Constraints: []conjunction{{All: []condition{
		{Attribute: "namespace", Values: []string{o.GetNamespace()}},
		{Attribute: "budgetResourceName", Values: []string{o.GetName()}},
		{Attribute: "name", Values: []string{value(entries[0], "name")}},
		{Attribute: "subject.team", Values: []string{"blue"}},
	}}}})
	require.Nil(t, b.project(o))
	b.grants[1].Constraints[0].All[3].Values = []string{"red"}
	partial := b.project(o)
	require.Equal(t, true, partial["partial"])
	require.NotContains(t, partial, "editable")
	require.Len(t, partial["value"].(fields)["budgets"], 1)
	b.grants[1].Constraints = nil
	require.Equal(t, true, b.project(o)["editable"])
	b.grants = b.grants[1:]
	require.Equal(t, true, b.project(o)["partial"])
	b.fine = false
	require.Equal(t, true, b.project(o)["editable"])
	b.writes = false
	require.NotContains(t, b.project(o), "editable")
}

func TestBudgetInventory(t *testing.T) {
	ctx := t.Context()
	op := Operator{Client: contractCluster(t), Namespace: "agentgateway-system"}
	issuer, id := testIdentity(t)
	id.fine = true
	id.namespaces = []string{op.Namespace, "team-a"}
	a := API{Operator: op, Identity: id, CostManagement: true}
	for _, ns := range []string{"team-a", "team-b"} {
		o := contractSample(t, "budget")
		o.SetNamespace(ns)
		o.SetLabels(map[string]string{managedBy: uiOwner})
		o.SetAnnotations(map[string]string{"private": "annotation-marker"})
		entries := objects(o.Object["spec"].(fields), "budgets")
		entries[0]["subject"] = fields{"user": "alice"}
		entries[0]["notifications"] = []any{fields{"channels": []any{fields{"type": "Webhook", "url": "https://private.invalid"}}}}
		_, err := op.Client.Resource(enterpriseBudgets).Namespace(ns).Create(ctx, o, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	get := func(group, ns string, code int) string {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/config/resources/llm.budget?namespace="+ns, nil)
		r.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"Groups": []string{group}}))
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, w.Body.String())
		body := w.Body.String()
		require.NotContains(t, body, "team-b/")
		require.NotContains(t, body, `"namespace":"team-b"`)
		require.NotContains(t, body, "annotation-marker")
		return body
	}
	get("admins", "team-b", 403)
	partial := get("admins", "", 200)
	require.NotContains(t, partial, "bob-daily")
	require.NotContains(t, partial, "private.invalid")
	require.NotContains(t, partial, "resourceVersion")
	require.Contains(t, partial, "alice-daily")
	policies := op.namespaced(managementPolicies)
	p, err := policies.Create(ctx, contractSample(t, "finops"), metav1.CreateOptions{})
	check(t, err)
	check(t, op.reconcileGrants(ctx))
	full := get("finops", "team-a", 200)
	require.Contains(t, full, "bob-daily")
	require.Contains(t, full, "private.invalid")
	require.Contains(t, full, "resourceVersion")
	a.DisableCostWrites = true
	require.NotContains(t, get("finops", "", 200), "private.invalid")
	a.DisableCostWrites = false
	check(t, policies.Delete(ctx, p.GetName(), metav1.DeleteOptions{}))
	require.JSONEq(t, partial, get("finops", "", 200))
	a.CostManagement = false
	get("admins", "", 403)
}
