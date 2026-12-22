package plugins

import (
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/api"
	agw "github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/wellknown"
)

func TestEnterpriseBackendReferences(t *testing.T) {
	var raw nativeObject
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: enterpriseagentgateway.solo.io/v1alpha1
kind: EnterpriseAgentgatewayBackend
metadata: {name: tools, namespace: team, labels: {tenant: ai}}
spec:
  mcp:
    targets: [{name: echo, static: {host: localhost, port: 7777}}]
`), &raw))
	b := projectBackend(&raw)
	require.NotNil(t, b)
	require.NoError(t, unstructured.SetNestedMap(raw.Object, map[string]any{"entConnector": map[string]any{}}, "spec", "policies"))
	require.Nil(t, projectBackend(&raw))
	c := &AgwCollections{Backends: krt.NewStaticCollection(nil, []*agw.AgentgatewayBackend{b.DeepCopy()})}
	ctx := krt.TestingDummyContext{}
	gk := EnterpriseBackendGVK.GroupKind()
	_, err := DefaultRouteBackend(ctx, c, "team", gk, "tools", nil, nil)
	require.Error(t, err)
	c.EnterpriseBackends = krt.NewStaticCollection(nil, []*agw.AgentgatewayBackend{b})
	c.EnterpriseBackendsByNamespace = krt.NewNamespaceIndex(c.EnterpriseBackends)
	refs := DefaultReferenceTypes(c)
	const key = "enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/team/tools"
	for _, resolve := range []func(krt.HandlerContext, string, schema.GroupKind, gwv1.ObjectName, *gwv1.Namespace, *gwv1.PortNumber) (*api.BackendReference, error){refs.RouteBackend, refs.PolicyBackend} {
		ref, err := resolve(ctx, "team", gk, "tools", nil, nil)
		require.NoError(t, err)
		require.Equal(t, key, ref.GetBackend())
		ref, err = resolve(ctx, "team", wellknown.AgentgatewayBackendGVK.GroupKind(), "tools", nil, nil)
		require.NoError(t, err)
		require.Equal(t, "team/tools", ref.GetBackend())
		_, err = resolve(ctx, "other", gk, "tools", nil, nil)
		require.Error(t, err)
	}
	targets, err := refs.PolicyTargets(ctx, "team", "tools", gk, nil, nil)
	require.NoError(t, err)
	require.Equal(t, gk.Kind, targets[0].GetBackend().GetKind())
	selector := agw.LocalPolicyTargetSelectorWithSectionName{LocalPolicyTargetSelector: agw.LocalPolicyTargetSelector{Kind: gwv1.Kind(gk.Kind), Group: gwv1.Group(gk.Group), MatchLabels: map[string]string{"tenant": "ai"}}}
	byLabel := refs.PolicyTargetsBySelector(ctx, "team", selector)
	require.Len(t, byLabel, 1)
	require.Equal(t, targets, byLabel[0].PolicyTargets)
	require.Empty(t, refs.PolicyTargetsBySelector(ctx, "other", selector))
	oss, err := refs.PolicyTargets(ctx, "team", "tools", wellknown.AgentgatewayBackendGVK.GroupKind(), nil, nil)
	require.NoError(t, err)
	require.NotEqual(t, attachmentName(oss[0]), attachmentName(targets[0]))
	selector.SectionName = new(gwv1.SectionName("echo"))
	named, err := refs.PolicyTargets(ctx, "team", "tools", gk, selector.SectionName, nil)
	require.NoError(t, err)
	selected := refs.PolicyTargetsBySelector(ctx, "team", selector)
	require.Len(t, selected, 1)
	base := &api.Policy{Kind: &api.Policy_Backend{Backend: &api.BackendPolicySpec{Kind: &api.BackendPolicySpec_McpAuthorization_{McpAuthorization: &api.BackendPolicySpec_McpAuthorization{Allow: []string{"true"}}}}}}
	for _, target := range []*api.PolicyTarget{named[0], selected[0].PolicyTargets[0]} {
		denied := ClonePoliciesForTarget([]*api.Policy{base}, target)[0]
		require.Nil(t, denied.Target.GetBackend().Section)
		require.Equal(t, []string{"true"}, denied.GetBackend().GetMcpAuthorization().Deny)
		require.Equal(t, "echo", target.GetBackend().GetSection())
		require.Equal(t, []string{"true"}, base.GetBackend().GetMcpAuthorization().Allow)
	}
}

func TestEnterpriseBackendRefusesUnsafeInlinePolicies(t *testing.T) {
	for _, spec := range []string{
		`mcp: {targets: [{name: echo, static: {host: localhost, port: 7777}}]}
policies: {mcp: {authentication: {}}}`,
		`policies: {authorization: {action: Deny, policy: {matchExpressions: ["ent.has_role('blocked')"]}}}`,
		`policies: {mcp: {authorization: {action: Deny, policy: {matchExpressions: ["ent.has_role(jwt.team)"]}}}}`,
		`ai: {groups: [{providers: [{name: x, openai: {}, policies: {authorization: {action: Deny, policy: {matchExpressions: ["true && ent.has_role('blocked')"]}}}}]}]}`,
	} {
		var body map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(spec), &body))
		raw := &nativeObject{Object: map[string]any{"metadata": map[string]any{"name": "tools"}, "spec": body}}
		require.Nil(t, projectBackend(raw), spec)
	}
}
