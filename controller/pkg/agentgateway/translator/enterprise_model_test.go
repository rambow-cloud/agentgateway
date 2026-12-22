package translator

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/utils"
)

func TestEnterpriseModelRouting(t *testing.T) {
	raw := &unstructured.Unstructured{}
	sample, err := os.ReadFile("../../../../deploy/enterprise/contracts/samples/model-auto.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(sample, raw))
	raw.SetUID("adaptive")
	raw.SetGeneration(1)
	virtual, auto, ok := plugins.ProjectModel(raw)
	require.True(t, ok)
	require.Equal(t, "Top", auto.Select)
	require.Len(t, auto.Targets, 2)
	gvk := plugins.EnterpriseModelGVK
	require.Equal(t, gvk, modelGVK(virtual))
	ns := virtual.Namespace
	parent := RouteParentReference{ListenerKey: "gw/http", ParentGateway: types.NamespacedName{Namespace: ns, Name: "agentgateway-proxy"}}
	refs := []RouteParentRefs{}
	var models []*agentgateway.AgentgatewayModel
	for _, id := range []string{"internal-fast", "internal-premium"} {
		concrete := raw.DeepCopy()
		concrete.SetName(id)
		concrete.SetUID(types.UID(id))
		unstructured.RemoveNestedField(concrete.Object, "spec", "virtualModel")
		require.NoError(t, unstructured.SetNestedField(concrete.Object, "OpenAI", "spec", "provider"))
		require.NoError(t, unstructured.SetNestedField(concrete.Object, "Internal", "spec", "visibility"))
		m, route, ok := plugins.ProjectModel(concrete)
		require.True(t, ok)
		require.Nil(t, route)
		models = append(models, m)
		refs = append(refs, RouteParentRefs{Route: utils.TypedNamespacedName{Kind: gvk.Kind, Namespace: ns, Name: id}, Refs: []RouteParentReference{parent}})
		// Never strip unknown provider policy fields when adapting a model.
		require.NoError(t, unstructured.SetNestedMap(concrete.Object, map[string]any{"entTokenExchange": map[string]any{}}, "spec", "policies"))
		_, _, ok = plugins.ProjectModel(concrete)
		require.False(t, ok)
	}
	source := plugins.ModelSource{GVK: gvk, Models: krt.NewStaticCollection(nil, models)}
	c := &plugins.AgwCollections{EnterpriseModels: krt.NewStaticCollection(nil, []*unstructured.Unstructured{raw}), ModelSources: map[schema.GroupKind]plugins.ModelSource{gvk.GroupKind(): source}}
	other := &agentgateway.AgentgatewayModel{ObjectMeta: metav1.ObjectMeta{Name: "internal-fast", Namespace: ns}}
	inputs := RouteContextInputs{Collections: c, Models: krt.NewStaticCollection(nil, []*agentgateway.AgentgatewayModel{other}), ParentRefs: krt.NewStaticCollection(nil, refs)}
	ctx := inputs.WithCtx(krt.TestingDummyContext{})
	route, _, err := translateVirtualModel(ctx, virtual, parent)
	require.NoError(t, err)
	targets := route.GetAuto().GetTargets()
	require.Len(t, targets, 2)
	for i, m := range models {
		require.Equal(t, m.Name, targets[i].Model)
		require.Equal(t, modelRouteKey(m, parent), targets[i].GetRoute())
		require.NotEqual(t, modelRouteKey(other, parent), targets[i].GetRoute())
		require.False(t, targets[i].Invalid)
	}
	parent.ListenerKey = "gw/other"
	invalid, _, err := translateVirtualModel(ctx, virtual, parent)
	require.ErrorContains(t, err, "not attached")
	for _, target := range invalid.GetAuto().GetTargets() {
		require.True(t, target.Invalid)
		require.Nil(t, target.Route)
	}
	parent.ListenerKey = "gw/http"
	recreated := virtual.DeepCopy()
	recreated.UID = "new"
	_, _, err = translateVirtualModel(ctx, recreated, parent)
	require.ErrorContains(t, err, "unavailable")
}
