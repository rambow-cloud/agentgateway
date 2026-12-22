package enterprise

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBudgetWrites(t *testing.T) {
	ctx := t.Context()
	op := Operator{Client: contractCluster(t), Namespace: "agentgateway-system"}
	issuer, id := testIdentity(t)
	id.cluster = "prod"
	id.namespaces = []string{op.Namespace, "team-a"}
	api := API{Operator: op, Identity: id, CostManagement: true}
	const name = "office"
	cli := op.Client.Resource(enterpriseBudgets).Namespace("team-a")
	get := func() *object {
		o, err := cli.Get(ctx, name, metav1.GetOptions{})
		check(t, err)
		return o
	}
	spec := contractSample(t, "budget").Object["spec"].(fields)
	entries := objects(spec, "budgets")
	entries[0]["notifications"] = []any{fields{"channels": []any{fields{"type": "Webhook", "url": "https://example.invalid/private"}}}}
	entries[1]["limit"].(fields)["amount"] = int64(18446744073709)
	group := "writers"
	ns := "team-a"
	cluster := "prod"
	write := func(method, rev string, code int) string {
		t.Helper()
		data, err := json.Marshal(fields{"value": spec})
		check(t, err)
		r := httptest.NewRequest(method, "/api/config/resources/llm.budget/"+name+"?namespace="+ns+"&cluster="+cluster, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"Groups": []string{group}}))
		if rev == "*" {
			r.Header.Set("If-None-Match", rev)
		} else if rev != "" {
			r.Header.Set("If-Match", rev)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "private")
		return w.Body.String()
	}
	write("PUT", "", 428)
	cluster = "other"
	write("PUT", "*", 403)
	cluster = "prod"
	ns = "team-b"
	write("PUT", "*", 403)
	ns = "team-a"
	group = "readers"
	write("PUT", "*", 403)
	group = "writers"
	write("PUT", "*", 200)
	write("PUT", "*", 409)
	original := get()
	require.Equal(t, spec, original.Object["spec"])
	rev := original.GetResourceVersion()
	rule := objects(entries[0], "notifications")[0]
	rule["thresholdPercent"] = json.Number("90.000000000000001")
	require.Contains(t, write("PUT", rev, 422), "spec.budgets[0].notifications[0].thresholdPercent")
	delete(rule, "thresholdPercent")
	entries[1]["limit"].(fields)["amount"] = json.Number("18446744073709.001")
	require.Contains(t, write("PUT", rev, 422), "spec.budgets[1].limit.amount")
	require.Equal(t, rev, get().GetResourceVersion())
	entries[1]["limit"].(fields)["amount"] = int64(0)
	require.Contains(t, write("PUT", rev, 422), "spec.budgets")
	require.Equal(t, rev, get().GetResourceVersion())
	entries[1]["limit"].(fields)["amount"] = int64(42)
	api.DisableCostWrites = true
	write("PUT", rev, 403)
	api.DisableCostWrites = false

	// Install the administrator grant before switching. A coarse role alone
	// cannot recover access if the policy is removed or has not been accepted.
	policies := op.namespaced(managementPolicies)
	install := func() {
		t.Helper()
		_, err := policies.Create(ctx, contractSample(t, "admins"), metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	update := func(amount int64) {
		t.Helper()
		entries[1]["limit"].(fields)["amount"] = amount
		write("PUT", rev, 200)
		latest := get()
		require.Equal(t, spec, latest.Object["spec"])
		require.NotEqual(t, rev, latest.GetResourceVersion())
		rev = latest.GetResourceVersion()
	}
	install()
	group = "platform-admins"
	write("PUT", rev, 403)
	id.fine = true
	write("PUT", rev, 403)
	check(t, op.reconcileGrants(ctx))
	update(42)
	check(t, policies.Delete(ctx, "admins", metav1.DeleteOptions{}))
	write("DELETE", rev, 403)
	install()
	check(t, op.reconcileGrants(ctx))
	update(41)
	id.fine = false
	write("DELETE", rev, 403)
	group = "admins"
	update(40)
	id.fine = true
	write("PUT", rev, 403)
	p := contractSample(t, "finops")
	grant := objects(p.Object["spec"].(fields), "grants")[0]
	grant["constraints"] = []any{fields{"all": []any{fields{"attribute": "subject.virtualKey", "values": []any{"alice", "bob"}}}}}
	_, err := policies.Create(ctx, p, metav1.CreateOptions{})
	check(t, err)
	check(t, op.reconcileGrants(ctx))
	group = "finops"
	entries[1]["limit"].(fields)["amount"] = int64(39)
	entries[1]["subject"] = fields{"virtualKey": "carol"}
	write("PUT", rev, 403)
	require.Equal(t, rev, get().GetResourceVersion())
	entries[1]["subject"] = fields{"virtualKey": "bob"}
	write("PUT", rev, 200)
	updated := get()
	require.Equal(t, spec, updated.Object["spec"])
	write("DELETE", rev, 409)
	write("PUT", rev, 409)
	// A client cannot make an out-of-scope budget writable by replacing its subject.
	objects(updated.Object["spec"].(fields), "budgets")[1]["subject"] = fields{"virtualKey": "carol"}
	updated, err = cli.Update(ctx, updated, metav1.UpdateOptions{})
	check(t, err)
	write("PUT", updated.GetResourceVersion(), 403)
	write("DELETE", updated.GetResourceVersion(), 403)
	id.fine = false
	group = "writers"
	updated.SetLabels(nil)
	external, err := cli.Update(ctx, updated, metav1.UpdateOptions{})
	check(t, err)
	write("PUT", external.GetResourceVersion(), 403)
	write("DELETE", external.GetResourceVersion(), 403)
	external.SetLabels(map[string]string{managedBy: uiOwner})
	owned, err := cli.Update(ctx, external, metav1.UpdateOptions{})
	check(t, err)
	write("DELETE", owned.GetResourceVersion(), 200)
	_, err = cli.Get(ctx, name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}
