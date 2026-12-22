package contracts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// Only install into an isolated API server. Never overwrite an existing CRD.
func TestEnterpriseContracts(t *testing.T) {
	root := os.Getenv("AGW_CONTRACTS")
	if root == "" {
		t.Skip("set AGW_CONTRACTS to the verified reference bundle")
	}
	isolated := false
	env := envtest.Environment{
		UseExistingCluster:    &isolated,
		CRDDirectoryPaths:     []string{filepath.Join(root, "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "agentgateway-system"}}
	if err := c.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, valid, invalid string }{
		{"identity", "name: default", "name: other"},
		{"identity", "audiences: [agentgateway-connectors]", "audiences: []"},
		{"budget", "unit: Day", "unit: Day\n      alignment: Calendar"},
		{"parameters", "enabled: true", "enabled: invalid"},
		{"model-auto", "select: Top", "select: Bottom"},
		{"model-auto", "name: internal-fast", "name: internal-fast\n          kind: EnterpriseAgentgatewayModel"},
		{"role", "group: [platform]", "group: []"},
		{"policy", "entBudgetEnforcement: {}", "entBudgetEnforcement: {onNoMatchingBudget: Deny}"},
		{"rbac", "accessLevel: view", "accessLevel: write"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("samples", tc.file+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, invalid := range []bool{false, true} {
				body := string(raw)
				if invalid {
					body = strings.Replace(body, tc.valid, tc.invalid, 1)
				}
				obj := &unstructured.Unstructured{}
				if err := yaml.Unmarshal([]byte(body), obj); err != nil {
					t.Fatal(err)
				}
				patch, err := json.Marshal(obj)
				if err != nil {
					t.Fatal(err)
				}
				err = c.Patch(t.Context(), obj, client.RawPatch(types.ApplyPatchType, patch),
					client.FieldOwner("contract-test"), client.DryRunAll, client.FieldValidation("Strict"))
				if invalid {
					// SSA rejects a string in a boolean field while constructing
					// the typed patch, before normal admission validation.
					if tc.file == "parameters" && err != nil && strings.Contains(err.Error(), ".spec.sharedExtensions.ratelimiter.enabled: expected boolean") {
						continue
					}
					if !apierrors.IsInvalid(err) {
						t.Fatalf("expected validation error, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("ratelimit", func(t *testing.T) {
		body, err := os.ReadFile("samples/ratelimit.yaml")
		if err != nil {
			t.Fatal(err)
		}
		r := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, r); err != nil {
			t.Fatal(err)
		}
		spec := r.DeepCopy().Object["spec"]
		if err := c.Create(t.Context(), r, client.FieldValidation("Strict")); err != nil {
			t.Fatal(err)
		}
		status := map[string]any{"state": "ACCEPTED", "observedGeneration": r.GetGeneration()}
		r.Object["status"] = status
		if err := c.Status().Update(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(r.GroupVersionKind())
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(r), stored); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(spec, stored.Object["spec"]) || !reflect.DeepEqual(stored.Object["status"], status) {
			t.Fatalf("spec or status lost: %v", stored.Object)
		}
	})
}
