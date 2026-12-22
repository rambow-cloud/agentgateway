package contracts

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func TestInstalledResourcePersistence(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	isolated := false
	env := envtest.Environment{UseExistingCluster: &isolated, CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "controller", "install", "helm", "agentgateway-enterprise", "crds")}, ErrorIfCRDPathMissing: true}
	server := env.ControlPlane.GetAPIServer()
	server.CertDir = t.TempDir()
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	c, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	ctx := t.Context()
	raw, err := os.ReadFile("samples/budget.yaml")
	require.NoError(t, err)
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(raw, obj))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: obj.GetNamespace()}}))
	checkBudgetPolicy(t, c)
	t.Run("cluster role bindings", func(t *testing.T) { checkClusterRole(t, c) })
	require.NoError(t, c.Create(ctx, obj, client.FieldValidation("Strict")))
	spec := func(o *unstructured.Unstructured) map[string]any { return o.Object["spec"].(map[string]any) }
	entries := spec(obj)["budgets"].([]any)
	require.Len(t, entries, 2)
	update := func(items []any) {
		spec(obj)["budgets"] = items
		require.NoError(t, c.Update(ctx, obj, client.FieldValidation("Strict")))
	}
	update(entries[:1])
	usd := entries[1].(map[string]any)
	usd["limit"].(map[string]any)["amount"] = int64(18446744073709)
	usd["window"] = map[string]any{"unit": "Month", "alignment": "Calendar", "timeZone": "Asia/Shanghai"}
	usd["onUnresolvedSubject"] = "Block"
	usd["notifications"] = []any{map[string]any{"thresholdPercent": int64(80), "channels": []any{map[string]any{
		"type": "Webhook", "url": "https://example.invalid/alert", "body": "notify",
		"secretRef": map[string]any{"name": "alerts", "key": "url"},
	}}}}
	for i := 2; i < 64; i++ {
		entry := spec(obj.DeepCopy())["budgets"].([]any)[0].(map[string]any)
		entry["name"] = fmt.Sprintf("budget-%d", i)
		entry["subject"] = map[string]any{"user": fmt.Sprintf("user-%d", i)}
		entries = append(entries, entry)
	}
	update(entries)
	require.Equal(t, entries, spec(obj)["budgets"])
	for _, bad := range []string{"empty", "duplicate", "65", "dimensions", "usd", "tokens", "calendar", "notification"} {
		t.Run(bad, func(t *testing.T) {
			invalid := obj.DeepCopy()
			full := spec(invalid)["budgets"].([]any)
			first := full[0].(map[string]any)
			switch bad {
			case "empty":
				spec(invalid)["budgets"] = []any{}
			case "duplicate":
				first["name"] = usd["name"]
			case "65":
				extra := map[string]any{"name": "extra", "limit": first["limit"], "window": first["window"], "onBudgetExceeded": "Block"}
				spec(invalid)["budgets"] = append(full, extra)
			case "dimensions":
				subject := map[string]any{}
				for i := 0; i < 17; i++ {
					subject[fmt.Sprintf("field%d", i)] = "x"
				}
				first["subject"] = subject
			case "usd":
				first["limit"] = map[string]any{"unit": "USD", "amount": int64(18446744073710)}
			case "tokens":
				first["limit"] = map[string]any{"unit": "Tokens", "amount": int64(4294967296)}
			case "calendar":
				first["window"].(map[string]any)["alignment"] = "Calendar"
			case "notification":
				first["notifications"] = []any{map[string]any{"channels": []any{map[string]any{"type": "Slack", "url": "https://example.invalid", "secretRef": map[string]any{"name": "alerts"}}}}}
			}
			err := c.Update(ctx, invalid, client.FieldValidation("Strict"))
			require.True(t, apierrors.IsInvalid(err), "expected invalid update, got %v", err)
		})
	}
	generation := obj.GetGeneration()
	status := map[string]any{"conditions": []any{map[string]any{
		"type": "Accepted", "status": "True", "lastTransitionTime": "2026-12-01T00:00:00Z",
		"observedGeneration": generation, "reason": "Stored", "message": "contract test",
	}}}
	obj.Object["status"] = status
	require.NoError(t, c.Status().Update(ctx, obj, client.FieldValidation("Strict")))
	require.Equal(t, generation, obj.GetGeneration())
	// Keep etcd and the serving certificates, but restart the API server and
	// build a fresh REST client before exporting the persisted YAML.
	require.NoError(t, server.Stop())
	require.NoError(t, server.Start())
	fresh, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(obj.GroupVersionKind())
	require.NoError(t, fresh.Get(ctx, client.ObjectKeyFromObject(obj), stored))
	require.Equal(t, obj.GetResourceVersion(), stored.GetResourceVersion())
	data, err := yaml.Marshal(stored)
	require.NoError(t, err)
	exported := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(data, exported))
	require.Equal(t, spec(obj), spec(exported))
	require.Equal(t, status, exported.Object["status"])
}

func checkBudgetPolicy(t *testing.T, c client.Client) {
	t.Helper()
	ctx := t.Context()
	raw, err := os.ReadFile("samples/policy.yaml")
	require.NoError(t, err)
	policy := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(raw, policy))
	require.NoError(t, c.Create(ctx, policy, client.FieldValidation("Strict")))
	spec := policy.Object["spec"].(map[string]any)
	traffic := spec["traffic"].(map[string]any)
	require.Equal(t, map[string]any{}, traffic["entBudgetEnforcement"])
	spec["targetSelectors"] = []any{map[string]any{"kind": "Gateway", "group": "gateway.networking.k8s.io", "matchLabels": map[string]any{"team": "finance"}}}
	require.True(t, apierrors.IsInvalid(c.Update(ctx, policy.DeepCopy(), client.FieldValidation("Strict"))))
	delete(spec, "targetRefs")
	for _, from := range []string{"Same", "All", "Selector"} {
		ns := map[string]any{"from": from}
		traffic["entBudgetEnforcement"] = map[string]any{"discovery": map[string]any{"namespaces": ns}, "onNoMatchingBudget": "Block"}
		if from == "Selector" {
			require.True(t, apierrors.IsInvalid(c.Update(ctx, policy.DeepCopy(), client.FieldValidation("Strict"))))
			ns["selector"] = map[string]any{"matchExpressions": []any{map[string]any{"key": "team", "operator": "In", "values": []any{"finance", "sales"}}}}
		}
		expect := policy.DeepCopy()
		require.NoError(t, c.Update(ctx, policy, client.FieldValidation("Strict")))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(policy), policy))
		require.Equal(t, expect.Object["spec"], policy.Object["spec"])
		spec = policy.Object["spec"].(map[string]any)
		traffic = spec["traffic"].(map[string]any)
	}
	delete(traffic, "entBudgetEnforcement")
	require.NoError(t, c.Update(ctx, policy, client.FieldValidation("Strict")))
	require.NotContains(t, policy.Object["spec"].(map[string]any)["traffic"], "entBudgetEnforcement")
}
