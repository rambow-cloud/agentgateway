package agentgatewaybackend

import (
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	agw "github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/utils"
	"github.com/agentgateway/agentgateway/controller/pkg/wellknown"
)

func TestEnterpriseBackendMCP(t *testing.T) {
	var backend agw.AgentgatewayBackend
	require.NoError(t, yaml.Unmarshal([]byte(`
metadata: {name: tools, namespace: team}
spec:
  mcp:
    targets: [{name: echo, static: {host: localhost, port: 7777}}]
`), &backend))
	gvk := plugins.EnterpriseBackendGVK
	ancestor := &utils.AncestorBackend{Gateway: types.NamespacedName{Namespace: "team", Name: "ingress"}, Backend: utils.TypedNamespacedName{Namespace: "team", Name: "tools", Kind: gvk.Kind}}
	index := krt.NewIndex(krt.NewStaticCollection(nil, []*utils.AncestorBackend{ancestor}), "ancestors", func(a *utils.AncestorBackend) []utils.TypedNamespacedName {
		return []utils.TypedNamespacedName{a.Backend}
	})
	c := &plugins.AgwCollections{}
	refs := plugins.BuildReferenceIndex(index, nil, plugins.DefaultReferenceTypes(c))
	ctx := plugins.PolicyCtx{Krt: krt.TestingDummyContext{}, SourceGVK: gvk, Collections: c, References: refs}
	status, resources := TranslateAgwBackend(ctx, &backend, refs)
	require.Len(t, resources, 2, "%v", status.Conditions)
	const key = "enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/team/tools"
	for _, res := range resources {
		be := res.Resource.GetBackend()
		require.Equal(t, gvk.Kind, be.Name.GetKind())
		if mcp := be.GetMcp(); mcp != nil {
			require.Equal(t, key, be.Key)
			require.Equal(t, key+"/echo", mcp.Targets[0].Backend.GetBackend())
		} else {
			require.Equal(t, key+"/echo", be.Key)
		}
	}
	ctx.SourceGVK = wellknown.AgentgatewayBackendGVK
	_, resources = TranslateAgwBackend(ctx, &backend, refs)
	require.Empty(t, resources)
}
