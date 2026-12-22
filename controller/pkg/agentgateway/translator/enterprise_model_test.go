package translator

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/util/sets"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/utils"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
	"github.com/agentgateway/agentgateway/controller/pkg/wellknown"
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

func TestEnterpriseModelRejectionAndRecovery(t *testing.T) {
	opts := krtutil.NewKrtOptions(t.Context().Done(), nil)
	gvk := plugins.EnterpriseModelGVK
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
		"metadata": map[string]any{"namespace": "prod", "name": "chat", "uid": "one", "generation": int64(1)},
		"spec":     map[string]any{"provider": "OpenAI", "parentRefs": []any{map[string]any{"name": "gateway"}}},
	}}
	input := krt.NewMutableCollection[*agentgateway.AgentgatewayModel](nil, nil, opts.ToOptions("test/models")...)
	gateway := types.NamespacedName{Namespace: "prod", Name: "gateway"}
	setup := RouteContextInputs{
		ControllerName: "test.io/gw",
		References:     plugins.ReferenceTypes{AllowedParentReferences: sets.New(wellknown.GatewayGVK.GroupKind())},
		RouteParents:   attachmentTestResolver{parent: &ParentInfo{ParentGateway: gateway, ListenerKey: "prod/gateway.http", SectionName: "http", AllowedKinds: []gwv1.RouteGroupKind{toRouteKind(gvk)}}},
	}
	setup.ParentRefs = routeParentRefsCollection(setup, input.AsCollection(), gvk, opts)
	require.True(t, setup.ParentRefs.WaitUntilSynced(t.Context().Done()))
	for i, valid := range []bool{true, false, true} {
		raw.SetGeneration(int64(i + 1))
		if !valid {
			require.NoError(t, unstructured.SetNestedMap(raw.Object, map[string]any{"entAws": map[string]any{}}, "spec", "policies"))
		} else {
			unstructured.RemoveNestedField(raw.Object, "spec", "policies")
		}
		m, _, ok := plugins.ProjectModel(raw)
		require.Equal(t, valid, ok)
		if valid {
			input.UpdateObject(m)
		} else {
			input.DeleteObject("prod/chat")
		}
		require.Eventually(t, func() bool { return (len(setup.ParentRefs.List()) == 1) == valid }, 5*time.Second, 10*time.Millisecond)
		st, resources := TranslateModel(setup.WithCtx(krt.TestingDummyContext{}), m)
		require.Equal(t, valid, len(resources) > 0)
		require.Len(t, st.Parents, 1)
		var resolved *metav1.Condition
		for j := range st.Parents[0].Conditions {
			if st.Parents[0].Conditions[j].Type == "ResolvedRefs" {
				resolved = &st.Parents[0].Conditions[j]
			}
		}
		require.NotNil(t, resolved)
		require.Equal(t, int64(i+1), resolved.ObservedGeneration)
		require.Equal(t, valid, resolved.Status == "True")
	}
	for expr, valid := range map[string]bool{
		"ent.has_role('blocked')":                         false,
		"!ent.has_role(request.headers['role'])":          false,
		"request.headers['user'] == 'ent.has_role(test)'": true,
		"request.method == 'POST'":                        true,
	} {
		auth := map[string]any{"action": "Deny", "policy": map[string]any{"matchExpressions": []any{expr}}}
		require.NoError(t, unstructured.SetNestedMap(raw.Object, auth, "spec", "policies", "authorization"))
		model, _, ok := plugins.ProjectModel(raw)
		require.True(t, ok)
		source := plugins.ModelSource{GVK: gvk, Models: krt.NewStaticCollection(nil, []*agentgateway.AgentgatewayModel{model})}
		ctx := RouteContextInputs{
			Collections: &plugins.AgwCollections{ModelSources: map[schema.GroupKind]plugins.ModelSource{gvk.GroupKind(): source}},
		}.WithCtx(krt.TestingDummyContext{})
		parent := RouteParentReference{ParentGateway: gateway, ListenerKey: "prod/gateway.http"}
		direct, err := convertAgentgatewayModel(ctx, model, parent)
		require.Equal(t, valid, err == nil, "%s: %v", expr, err)
		target := agentgateway.FailoverModelTarget{}
		target.ModelRef.Name = "chat"
		virtual := &agentgateway.AgentgatewayModel{Name: "adaptive", Namespace: "prod"}
		virtual.SetGroupVersionKind(gvk)
		virtual.Spec.VirtualModel = &agentgateway.VirtualModel{Failover: &agentgateway.FailoverModelRouting{Targets: []agentgateway.FailoverModelTarget{target}}}
		backend, err := modelFailoverBackend(ctx, virtual, parent)
		require.Equal(t, valid, err == nil, "%s: %v", expr, err)
		if !valid {
			require.Empty(t, direct)
			require.Nil(t, backend)
			require.ErrorContains(t, err, "requires traffic roles")
		}
	}
}
