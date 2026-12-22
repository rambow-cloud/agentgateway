package enterprise

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	budgetconfig "github.com/agentgateway/agentgateway/controller/pkg/budgets"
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

func TestBudgetResourceStatus(t *testing.T) {
	o := contractSample(t, "budget")
	o.SetGeneration(3)
	o.Object["status"] = fields{"conditions": []any{fields{"type": "Enforced", "reason": "NotReferenced", "status": "False", "message": "private diagnostic", "observedGeneration": int64(3)}}}
	b := budgetAccess{caller: subject{user: "alice", roles: []string{"global.Reader"}}}
	row := b.project(o)
	require.Equal(t, "NotReferenced", row["reason"])
	require.NotContains(t, row, "message")
	o.SetGeneration(4)
	require.NotContains(t, b.project(o), "reason")
	o.SetGeneration(3)
	objects(o.Object["spec"].(fields), "budgets")[0]["subject"] = fields{"user": "alice"}
	b.fine = true
	require.NotContains(t, b.project(o), "reason")
}

func TestBudgetDiagnostics(t *testing.T) {
	o := contractSample(t, "budget")
	o.SetGeneration(2)
	reader := budgetAccess{caller: subject{user: "alice", roles: []string{"global.Reader"}}}
	visible := objects(o.Object["spec"].(fields), "budgets")[0]
	visible["subject"] = fields{"user": "alice"}
	c := fields{"type": "Enforced", "reason": "InvalidDimensionExpression", "status": "False", "observedGeneration": int64(2), "message": `Budget entry "bob-daily-usd" dimension "virtualKey": invalid CEL syntax. https://private.invalid`}
	o.Object["status"] = fields{"conditions": []any{c}}
	row := reader.project(o)
	require.Equal(t, map[string][]string{"bob-daily-usd": {"Invalid CEL expression: virtualKey"}}, row["entryWarnings"])
	require.NotContains(t, row["value"].(fields)["budgets"].([]fields)[1], "entryWarnings")
	require.NotContains(t, row, "message")
	o.SetGeneration(3)
	require.NotContains(t, reader.project(o), "entryWarnings")
	o.SetGeneration(2)
	reader.fine = true
	partial := reader.project(o)
	require.Equal(t, true, partial["partial"])
	require.NotContains(t, partial, "entryWarnings")
	require.NotContains(t, partial, "reason")
}

func TestCalendarBackendWarning(t *testing.T) {
	o := contractSample(t, "budget")
	items := objects(o.Object["spec"].(fields), "budgets")
	items[0]["window"] = fields{"unit": "Month", "alignment": "Calendar"}
	o.Object["status"] = fields{"conditions": []any{fields{"observedGeneration": o.GetGeneration(), "type": "Enforced", "status": "False", "reason": "EnforcementUnavailable", "message": "calendar-aligned windows are not supported by the rls budget backend; they require the postgres budget backend"}}}
	row := fields{}
	projectBudgetStatus(row, o, items)
	require.Equal(t, map[string][]string{"alice-daily-tokens": {"Calendar window not enforced · Requires PostgreSQL"}}, row["entryWarnings"])
}

func TestNativeBudgetBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	budgetBrowser(t, false)
}

func TestBudgetUsageBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	budgetBrowser(t, true)
}

func budgetBrowser(t *testing.T, live bool) {
	issuer, id := testIdentity(t)
	api := API{Operator: Operator{Client: contractCluster(t), Namespace: systemNS}, Identity: id, CostManagement: true}
	id.namespaces = []string{systemNS}
	id.cluster = "mgmt-cluster"
	names := []string{"global", "per-key-budgets"}
	var insert func(string, ...any)
	if live {
		api.Usage, insert = usageStore(t, "JSON")
		names = append(names, "unassigned")
	}
	for _, name := range names {
		o := contractSample(t, "budget")
		o.SetName(name)
		entry := fields{"name": name, "limit": fields{"unit": "USD", "amount": int64(1000000)}, "window": fields{"unit": "Month"}, "onBudgetExceeded": "Block"}
		if name == "per-key-budgets" {
			entry["limit"] = fields{"unit": "Tokens", "amount": int64(25)}
			entry["window"] = fields{"unit": "Day"}
			entry["subject"] = fields{"user": "alice"}
		}
		items := []any{entry}
		if live {
			if name == "per-key-budgets" {
				entry["limit"] = fields{"unit": "Tokens", "amount": int64(100)}
				items = append(items, fields{"name": "daily-cost", "subject": fields{"user": "*"}, "limit": fields{"unit": "USD", "amount": int64(10)}, "window": fields{"unit": "Day"}, "onBudgetExceeded": "Audit"})
			}
			for _, raw := range items {
				item := raw.(fields)
				key := entryID(systemNS, name, item)
				bounds := budgetWindow(time.Now(), value(item, "window", "unit"), "", "")
				amount := map[string]string{"global": "300000", "per-key-budgets": "110", "daily-cost": "3.25", "unassigned": "1000001"}[value(item, "name")]
				data, err := json.Marshal([]fields{{"entry": key, "event": key, "scope": key, "amount": amount, "start": bounds["start"], "end": bounds["end"]}})
				check(t, err)
				insert("INSERT INTO otel_logs_json SELECT now64(),toJSONString(map('cluster_name',?))::JSON,toJSONString(map('agw.ai.budgets.charges',?))::JSON", id.cluster, string(data))
			}
		} else if name == "global" {
			entry["window"] = fields{"unit": "Month", "alignment": "Calendar", "timeZone": "America/Nowhere"}
		} else {
			items = append(items, fields{"name": "engineering", "subject": fields{"department": "engineering"}, "limit": fields{"unit": "Tokens", "amount": int64(500)}, "window": fields{"unit": "Day"}, "onBudgetExceeded": "Block"})
		}
		o.Object["spec"] = fields{"budgets": items}
		created, err := api.namespaced(enterpriseBudgets).Create(t.Context(), o, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		accepted, enforced := budgetConditions(created, name != "unassigned", false, budgetconfig.Dimensions{"user": true})
		check(t, (BudgetStatusController{Operator: api.Operator}).updateBudgetStatus(t.Context(), created, accepted, enforced))
	}
	token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"admins"}})
	restricted := *id
	restricted.fine = true
	limited := api
	limited.Identity = &restricted
	args := []string{"budget-table.cjs", bearerUI(t, api, token), bearerUI(t, limited, token)}
	if live {
		reader := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"readers"}})
		args = append(args, bearerUI(t, api, reader))
	} else {
		_, err := api.namespaced(managementPolicies).Create(t.Context(), contractSample(t, "admins"), metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		check(t, api.reconcileGrants(t.Context()))
		admin := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"admins", "platform-admins"}})
		args = append(args, "", bearerUI(t, limited, admin))
	}
	out, err := exec.CommandContext(t.Context(), "node", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestBudgetNamespaceGrants(t *testing.T) {
	scope := []conjunction{{All: []condition{{"namespace", []string{"team-a"}}, {"subject.user", []string{"alice"}}}}}
	b := budgetAccess{writes: true, fine: true, grants: grants{{Access: "manage", Resource: budgets, Constraints: scope}, {Access: "view", Resource: budgetEntries}}}
	require.True(t, b.candidateNamespace("team-a"))
	require.False(t, b.candidateNamespace("team-b"))
	require.False(t, b.canWrite("team-a", "global", fields{"budgets": []any{fields{"name": "global"}}}))
	b.grants[0].Access = "view"
	require.False(t, b.candidateNamespace("team-a"))
}
