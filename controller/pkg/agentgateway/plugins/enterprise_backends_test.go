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
}
