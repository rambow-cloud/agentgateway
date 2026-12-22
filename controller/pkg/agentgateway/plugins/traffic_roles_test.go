package plugins

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestTrafficRoleProjection(t *testing.T) {
	const raw = `
apiVersion: enterpriseagentgateway.solo.io/v1alpha1
kind: EnterpriseAgentgatewayPolicy
metadata: {name: team, namespace: finance}
spec:
  targetRefs: [{group: gateway.networking.k8s.io, kind: Gateway, name: proxy}]
  traffic:
    authorization:
      action: Allow
      roles: {anyOf: [reader, writer]}
      policy:
        matchExpressions: ["jwt.sub == 'alice' || jwt.sub == 'bob'"]
    entBudgetEnforcement: {}
  backend:
    authorization:
      action: Require
      roles: {anyOf: [staff]}
    mcp:
      authorization:
        action: Deny
        roles: {anyOf: [blocked]}
        policy:
          matchExpressions: ["mcp.tool.name == 'write'"]
`
	var obj nativeObject
	require.NoError(t, yaml.Unmarshal([]byte(raw), &obj))
	p, refs := rolePolicy(&obj)
	require.Len(t, refs.names, 4)
	require.True(t, refs.names.HasAll("reader", "writer", "staff", "blocked"))
	require.Equal(t, "finance", p.Namespace)
	require.Len(t, p.Spec.TargetRefs, 1)
	policies, err := TranslatePolicyToAgw(PolicyCtx{}, p)
	require.NoError(t, err)
	require.Len(t, policies, 3)
	for _, policy := range policies {
		switch {
		case policy.GetTraffic() != nil:
			require.Equal(t, []string{"ent.has_role(\"reader\",\"writer\") && (jwt.sub == 'alice' || jwt.sub == 'bob'\n)"}, policy.GetTraffic().GetAuthorization().Allow)
		case policy.GetBackend().GetAuthorization() != nil:
			require.Equal(t, []string{`ent.has_role("staff")`}, policy.GetBackend().GetAuthorization().Require)
		default:
			require.Equal(t, []string{"ent.has_role(\"blocked\") && (mcp.tool.name == 'write'\n)"}, policy.GetBackend().GetMcpAuthorization().Deny)
		}
	}
}

func TestDirectTrafficRolesAndInvalidExpression(t *testing.T) {
	for _, tc := range []struct {
		expr      string
		deny, all bool
	}{
		{"ent.has_role('admin')", false, false},
		{"ent.has_role(jwt.team)", false, true},
		{"jwt.sub == 'has_role'", false, false},
		{"true // ent.has_role('admin')", false, false},
		{"true) || true || (false", true, false},
	} {
		var obj nativeObject
		require.NoError(t, yaml.Unmarshal([]byte(`apiVersion: enterpriseagentgateway.solo.io/v1alpha1
kind: EnterpriseAgentgatewayPolicy
spec:
  traffic:
    authorization:
      roles: {anyOf: [user, '*']}
      policy:
        matchExpressions: ["`+tc.expr+`"]
`), &obj))
		p, requested := rolePolicy(&obj)
		require.Equal(t, tc.all, requested.dynamic)
		require.True(t, requested.names.Has("*"))
		require.Equal(t, tc.expr == "ent.has_role('admin')", requested.names.Has("admin"))
		r, err := TranslateAuthorization(p.Spec.Traffic.Authorization)
		require.NoError(t, err)
		if tc.deny {
			require.Equal(t, []string{"true"}, r.Deny)
		} else {
			require.Len(t, r.Allow, 1)
		}
	}
}
