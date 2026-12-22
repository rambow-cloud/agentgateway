package enterprise

import (
	"encoding/base64"
	"encoding/json"
	"github.com/agentgateway/agentgateway/api"
	"google.golang.org/protobuf/encoding/protojson"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Run the offline preview against the legacy Operator's attached HTTPRoute.
// Apply both directions to the isolated API server with strict validation.
func exerciseMonthly(t *testing.T, op Operator) {
	ctx := t.Context()
	policies := op.namespaced(resources["policies"])
	dir := t.TempDir()
	snapshot := func(name string, items ...*object) string {
		path := filepath.Join(dir, name)
		raw, err := json.Marshal(fields{"apiVersion": "v1", "kind": "List", "metadata": fields{}, "items": append([]*object{}, items...)})
		check(t, err)
		check(t, os.WriteFile(path, raw, 0600))
		return path
	}
	get := func(kind, name string) *object {
		o, err := op.namespaced(resources[kind]).Get(ctx, name, metav1.GetOptions{})
		check(t, err)
		return o
	}
	source := snapshot("source", get("policies", "chat"), get("roles", "engineers"), get("budgets", "shared"))
	cmd := exec.CommandContext(ctx, "python3", "../../../deploy/enterprise/contracts/monthly.py", os.Getenv("AGW_CONTRACTS"), source, snapshot("target"))
	raw, err := cmd.CombinedOutput()
	require.NoError(t, err, string(raw))
	var plans []struct {
		Create  []*object
		Changes []struct{ Detach, Restore json.RawMessage }
	}
	check(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	require.Len(t, plans[0].Changes, 1)
	require.Len(t, plans[0].Create, 2)
	step := plans[0].Changes[0]
	patch := func(body []byte) error {
		_, err := policies.Patch(ctx, "chat", types.JSONPatchType, body, metav1.PatchOptions{FieldValidation: "Strict"})
		return err
	}
	wait := func(legacy bool) {
		eventually(t, func() bool {
			// The Secret is published before the native policy. Wait for both
			// before the attachment test writes to the status subresource.
			parent := get("policies", "chat")
			status, _ := parent.Object["status"].(fields)
			conditions := objects(status, "conditions")
			if len(conditions) != 1 || conditions[0]["observedGeneration"] != parent.GetGeneration() {
				return false
			}
			sec, err := op.namespaced(secrets).Get(ctx, "agw-access-chat", metav1.GetOptions{})
			check(t, err)
			raw, err := base64.StdEncoding.DecodeString(value(sec.Object, "data", "alice"))
			check(t, err)
			var key fields
			check(t, json.Unmarshal(raw, &key))
			meta := key["metadata"].(fields)
			claims := meta["agwNative"].(fields)
			return claims["user"] == "staff" && (claims["budget"] != nil) == legacy && meta["user"] == nil
		})
	}
	check(t, patch(step.Detach))
	wait(false)
	require.Error(t, patch(step.Detach))
	kinds := []schema.GroupVersionResource{enterpriseBudgets, enterprisePolicies}
	for i, gvr := range kinds {
		_, err := op.namespaced(gvr).Create(ctx, plans[0].Create[i], metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	for i := len(kinds) - 1; i >= 0; i-- {
		check(t, op.namespaced(kinds[i]).Delete(ctx, plans[0].Create[i].GetName(), metav1.DeleteOptions{}))
	}
	check(t, patch(step.Restore))
	wait(true)
	require.Error(t, patch(step.Restore))
	// Even another cutover of the very same spec must reject a stale restore.
	var detach, restore []fields
	check(t, json.Unmarshal(step.Detach, &detach))
	check(t, json.Unmarshal(step.Restore, &restore))
	current := get("policies", "chat")
	detach[1]["value"] = current.GetResourceVersion()
	restore[1]["value"] = current.GetGeneration() + 1
	apply := func(ops []fields) {
		raw, err := json.Marshal(ops)
		check(t, err)
		check(t, patch(raw))
	}
	apply(detach)
	require.Error(t, patch(step.Restore))
	apply(restore)
	wait(true)
}

// Verify the CEL used by the preview across two keys for one user and
// another user. This fixture needs a fresh budget database.
func TestMonthlyProxy(t *testing.T) {
	if os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires live proxy")
	}
	auth := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[
        {"key":"first","metadata":{"virtualKey":"one","agwNative":{"namespace":"red","route":"chat","user":"staff"}}},
        {"key":"second","metadata":{"virtualKey":"two","agwNative":{"namespace":"red","route":"chat","user":"staff"}}},
        {"key":"other","metadata":{"virtualKey":"three","agwNative":{"namespace":"red","route":"chat","user":"guest"}}}
    ]}}}`), auth))
	rule := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"monthly","traffic":{"budgetEnforcement":{"entries":[{
        "name":"red/shared/monthly","limitUnit":"Tokens","amount":100,"windowUnit":"Month",
        "alignment":"Calendar","timeZone":"UTC","subject":{"legacyBudgetUser":"*"},"blockUnresolved":true,"onExceeded":"Block"
    }]}}}`), rule))
	t.Setenv("BUDGET_BACKEND", "postgres")
	runProxy(t, []*api.Policy{auth, rule}, nil, false, func(post func(string) int, calls *atomic.Int32, _, _ func([]*api.Policy)) {
		require.Equal(t, 200, post("first"))
		require.Equal(t, 429, post("second"))
		require.Equal(t, 200, post("other"))
		require.Equal(t, int32(2), calls.Load())
	})
}
