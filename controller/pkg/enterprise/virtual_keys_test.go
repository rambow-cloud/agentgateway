package enterprise

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestVirtualKeySets(t *testing.T) {
	ctx := t.Context()
	issuer, id := testIdentity(t)
	id.namespaces = []string{"team-a"}
	id.cluster = "local"
	a := API{Operator: Operator{Client: contractCluster(t), Namespace: "team-a"}, Identity: id, CostManagement: true}
	keys := a.namespaced(secrets)
	get := func() *object {
		t.Helper()
		secret, err := keys.Get(ctx, "llm-keys", metav1.GetOptions{})
		check(t, err)
		return secret
	}
	var issued []string
	call := func(user, group, method string, in keyChange, rv string, status int) string {
		t.Helper()
		data, err := json.Marshal(in)
		check(t, err)
		req := httptest.NewRequest(method, "/api/config/virtual-keys", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"preferred_username": user, "Groups": []string{group}}))
		if rv != "" {
			req.Header.Set("If-Match", rv)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		require.Equal(t, status, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		for _, key := range issued {
			if bytes.Contains(w.Body.Bytes(), []byte(key)) {
				t.Fatal("previous credential returned")
			}
		}
		if method == "POST" && status == 200 {
			var result fields
			check(t, json.Unmarshal(w.Body.Bytes(), &result))
			key := value(result, "key")
			require.GreaterOrEqual(t, len(key), 26)
			issued = append(issued, key)
			return value(result, "id")
		}
		return w.Body.String()
	}
	alice := keyChange{Cluster: "local", Namespace: "team-a", KeySet: "llm-keys", ID: "a", Metadata: map[string]string{"user": "alice", "group": "engineering", "costCenter": "eng"}}
	bob := alice
	bob.ID = "b"
	bob.Metadata = map[string]string{"user": "bob", "group": "sales"}
	for _, role := range []string{"readers", "writers"} {
		call("alice", role, "GET", keyChange{}, "", 403)
		call("alice", role, "POST", alice, "", 403)
	}
	call("root", "admins", "POST", alice, "", 200)
	first := get()
	require.Equal(t, "llm-keys", first.GetLabels()[keySetLabel])
	call("root", "admins", "POST", alice, "", 409)
	wrong := alice
	wrong.Actor = "another"
	call("root", "admins", "POST", wrong, "", 403)
	wrong = alice
	wrong.Namespace = "team-b"
	call("root", "admins", "POST", wrong, "", 403)
	wrong = alice
	wrong.Cluster = "other"
	call("root", "admins", "POST", wrong, "", 403)
	wrong = alice
	wrong.Metadata = map[string]string{"user": "alice", "group": "engineering", "key": "never"}
	call("root", "admins", "POST", wrong, "", 422)
	id.fine = true
	call("alice", "admins", "POST", bob, "", 403)
	call("bob", "admins", "POST", bob, "", 403)
	forged := bob
	forged.Metadata = map[string]string{"user": "bob", "group": "sales", "user_id": "alice"}
	call("bob", "sales", "POST", forged, "", 403)
	duplicate := bob
	duplicate.KeySet = "other-keys"
	duplicate.ID = "a"
	otherID := call("bob", "sales", "POST", duplicate, "", 200)
	require.NotEqual(t, "a", otherID)
	bob.ID = "a"
	own := call("bob", "sales", "POST", bob, "", 200)
	require.NotEqual(t, otherID, own)
	require.NotEqual(t, "a", own)
	call("bob", "sales", "POST", bob, "", 409)
	bob.ID = own
	both := get()
	require.True(t, first.Object["data"].(fields)["a"] == both.Object["data"].(fields)["a"])
	require.Len(t, both.Object["data"], 2)
	list := call("alice", "admins", "GET", keyChange{}, "", 200)
	require.Contains(t, list, "costCenter")
	require.NotContains(t, list, "bob")
	require.NotContains(t, list, "keyHash")
	policy := contractSample(t, "admins")
	policy.SetNamespace("team-a")
	policy.Object["spec"].(fields)["grants"] = []any{fields{
		"name": "alice", "resource": virtualKeys, "accessLevel": "view",
		"constraints": []any{fields{"all": []any{fields{"attribute": "namespace", "values": []any{"team-a"}}, fields{"attribute": "user", "values": []any{"alice"}}}}},
	}}
	roles := a.namespaced(managementPolicies)
	_, err := roles.Create(ctx, policy, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	check(t, a.reconcileGrants(ctx))
	delegated := call("viewer", "platform-admins", "GET", keyChange{}, "", 200)
	require.Contains(t, delegated, "alice")
	require.NotContains(t, delegated, "bob")
	require.Contains(t, delegated, `"editable":false`)
	call("viewer", "platform-admins", "DELETE", alice, both.GetResourceVersion(), 403)
	check(t, roles.Delete(ctx, policy.GetName(), metav1.DeleteOptions{}))
	require.NotContains(t, call("viewer", "platform-admins", "GET", keyChange{}, "", 200), "alice")
	call("alice", "admins", "DELETE", bob, both.GetResourceVersion(), 403)
	call("bob", "sales", "DELETE", bob, first.GetResourceVersion(), 409)
	call("bob", "sales", "DELETE", bob, "", 428)
	a.DisableCostWrites = true
	call("bob", "sales", "DELETE", bob, both.GetResourceVersion(), 403)
	require.Contains(t, call("bob", "sales", "GET", keyChange{}, "", 200), `"editable":false`)
	a.DisableCostWrites = false
	call("bob", "sales", "DELETE", bob, both.GetResourceVersion(), 204)
	current := get()
	require.Len(t, current.Object["data"], 1)
	require.True(t, current.Object["data"].(fields)["a"] == first.Object["data"].(fields)["a"])
	current.SetLabels(nil)
	current, err = keys.Update(ctx, current, metav1.UpdateOptions{})
	check(t, err)
	call("bob", "sales", "POST", bob, "", 409)
	call("alice", "engineering", "DELETE", alice, current.GetResourceVersion(), 409)
	require.Equal(t, current.GetResourceVersion(), get().GetResourceVersion())
	require.NotContains(t, call("alice", "engineering", "GET", keyChange{}, "", 200), "llm-keys")
	sensitive := &object{Object: fields{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": fields{"name": "external", "labels": fields{keySetLabel: "demo"}}, "stringData": fields{
		"clear-id": `{"key":"clear-id","metadata":{"id":"clear-id","user":"alice","group":"engineering"}}`,
		"ok":       `{"key":"clear-field","metadata":{"id":"ok","user":"alice","group":"engineering","clear-field":"value","note":"prefix-clear-field"}}`,
	}}}
	_, err = keys.Create(ctx, sensitive, metav1.CreateOptions{})
	check(t, err)
	external := call("alice", "engineering", "GET", keyChange{}, "", 200)
	require.Contains(t, external, `"id":"ok"`)
	require.NotContains(t, external, "clear-")
	// No self-service escalation through legacy claims. Conflicting top-level
	// metadata wins and both the key and the original nested fields survive.
	legacy := `{"key":"test-existing","metadata":{"id":"a","user":"alice","group":"finance","team":"current","custom":{"team":"old","costCenter":"shared","user":"mallory","key":"bad","n":9007199254740993}}}`
	current.SetLabels(map[string]string{keySetLabel: "demo"})
	current.Object["data"].(fields)["a"] = base64.StdEncoding.EncodeToString([]byte(legacy))
	current, err = keys.Update(ctx, current, metav1.UpdateOptions{})
	check(t, err)
	update := keyChange{Cluster: "local", Namespace: "team-a", KeySet: "llm-keys", IDs: []string{"a"}}
	rv := current.GetResourceVersion()
	call("alice", "engineering", "PATCH", update, rv, 403)
	id.fine = false
	call("root", "admins", "PATCH", update, "", 428)
	call("root", "admins", "PATCH", update, "stale", 409)
	update.IDs = append(update.IDs, "missing")
	call("root", "admins", "PATCH", update, rv, 403)
	require.Equal(t, rv, get().GetResourceVersion())
	update.IDs = update.IDs[:1]
	call("root", "admins", "PATCH", update, rv, 204)
	upgraded := get()
	decoded, err := base64.StdEncoding.DecodeString(upgraded.Object["data"].(fields)["a"].(string))
	check(t, err)
	require.JSONEq(t, `{"key":"test-existing","metadata":{"id":"a","user":"alice","group":"finance","team":"current","costCenter":"shared","n":9007199254740993,"custom":{"team":"old","costCenter":"shared","user":"mallory","key":"bad","n":9007199254740993}}}`, string(decoded))
	require.Contains(t, string(decoded), "9007199254740993")
	call("root", "admins", "PATCH", update, upgraded.GetResourceVersion(), 204)
	require.Equal(t, upgraded.GetResourceVersion(), get().GetResourceVersion())
	require.NotContains(t, call("root", "admins", "GET", keyChange{}, "", 200), `"legacy":true`)
	a.CostManagement = false
	call("alice", "engineering", "GET", keyChange{}, "", 403)
}

func TestVirtualKeyBrowser(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	issuer, id := testIdentity(t)
	id.namespaces = []string{"team-a"}
	id.cluster = "local"
	a := API{Operator: Operator{Client: contractCluster(t), Namespace: "team-a"}, Identity: id, CostManagement: true}
	data := fields{}
	for name, group := range map[string]string{"carol": "finance", "dave": "engineering"} {
		entry, err := json.Marshal(fields{"key": "test-only-" + name, "metadata": fields{"id": name, "user": name + "@example.com", "group": group, "custom": fields{"team": name + "-team"}}})
		check(t, err)
		data[name] = string(entry)
	}
	_, err := a.namespaced(secrets).Create(t.Context(), &object{Object: fields{"apiVersion": "v1", "kind": "Secret", "metadata": fields{"name": "cost-demo-virtual-keys", "labels": fields{keySetLabel: "demo"}}, "type": "Opaque", "stringData": data}}, metav1.CreateOptions{})
	check(t, err)
	origin := func(api API, user, group string) string {
		return bearerUI(t, api, issuer.sign(fields{"preferred_username": user, "Groups": []string{group}}))
	}
	ro, self := a, a
	ro.DisableCostWrites = true
	fine := *id
	fine.fine = true
	self.Identity = &fine
	out, err := exec.CommandContext(t.Context(), "node", "virtual-keys.cjs", origin(a, "admin", "admins"), origin(ro, "admin", "admins"), origin(self, "carol@example.com", "finance")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
