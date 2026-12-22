package contracts

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func checkClusterRole(t *testing.T, c client.Client) {
	ctx := t.Context()
	raw, err := os.ReadFile("samples/role.yaml")
	require.NoError(t, err)
	binding := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(raw, binding))
	require.NoError(t, c.Create(ctx, binding, client.FieldValidation("Strict")))
	require.Empty(t, binding.GetNamespace())
	spec := binding.Object["spec"].(map[string]any)
	spec["roles"] = []any{"platform.reader"}
	require.NoError(t, c.Update(ctx, binding, client.FieldValidation("Strict")))
	require.Equal(t, int64(2), binding.GetGeneration())
	require.Equal(t, []any{"platform.reader"}, binding.Object["spec"].(map[string]any)["roles"])
	for _, tc := range []string{"name", "duplicate", "roles", "subject", "dimensions", "values", "length", "legacy"} {
		t.Run(tc, func(t *testing.T) {
			bad := binding.DeepCopy()
			spec := bad.Object["spec"].(map[string]any)
			first := spec["subjects"].([]any)[0].(map[string]any)
			dims := first["dimensions"].(map[string]any)
			switch tc {
			case "name":
				spec["roles"] = []any{"Team.Admin"}
			case "duplicate":
				spec["roles"] = []any{"ai-user", "ai-user"}
			case "roles":
				roles := []any{}
				for i := range 65 {
					roles = append(roles, fmt.Sprintf("role-%d", i))
				}
				spec["roles"] = roles
			case "subject":
				spec["subjects"] = []any{}
			case "dimensions":
				for i := range 16 {
					dims[fmt.Sprintf("field%d", i)] = []any{"x"}
				}
			case "values":
				dims["group"] = []any{}
			case "length":
				dims["group"] = []any{strings.Repeat("x", 257)}
			case "legacy":
				first["keyHash"] = strings.Repeat("0", 64)
			}
			err := c.Update(ctx, bad, client.FieldValidation("Strict"))
			if tc == "legacy" {
				require.True(t, apierrors.IsBadRequest(err), "%v", err)
				require.ErrorContains(t, err, "keyHash")
				return
			}
			require.True(t, apierrors.IsInvalid(err), "%v", err)
		})
	}
	require.NoError(t, c.Delete(ctx, binding))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(binding), binding)))
}
