package syncer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/translator"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/utils"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
	"github.com/agentgateway/agentgateway/controller/pkg/syncer/status"
)

type modelQueue struct{ events chan modelEvent }
type modelEvent struct {
	target status.Resource
	data   any
}

func (q modelQueue) Push(r status.Resource, v any) { q.events <- modelEvent{r, v} }
func (modelQueue) Run(context.Context)             {}

func TestEnterpriseModelStatus(t *testing.T) {
	opts := krtutil.NewKrtOptions(t.Context().Done(), nil)
	gvk := plugins.EnterpriseModelGVK
	parent := types.NamespacedName{Namespace: "prod", Name: "gateway"}
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
		"metadata": map[string]any{"namespace": "prod", "name": "smart", "uid": "one", "resourceVersion": "12", "generation": int64(1)},
		"spec": map[string]any{
			"parentRefs":   []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "gateway"}},
			"virtualModel": map[string]any{"auto": map[string]any{"select": "Top", "targets": []any{map[string]any{"modelRef": map[string]any{"name": "missing"}}}}},
		},
	}}
	m, _, ok := plugins.ProjectModel(raw)
	require.True(t, ok)
	models := krt.NewStaticCollection(nil, []*agentgateway.AgentgatewayModel{m})
	c := &plugins.AgwCollections{EnterpriseModels: krt.NewStaticCollection(nil, []*unstructured.Unstructured{raw}), ModelSources: map[schema.GroupKind]plugins.ModelSource{gvk.GroupKind(): {GVK: gvk, Models: models}}}
	ref := translator.RouteParentReference{OriginalReference: m.Spec.ParentRefs[0], ParentGateway: parent, ParentKey: utils.TypedNamespacedName{Kind: "Gateway", NamespacedName: parent}, ListenerKey: "prod/gateway.http", Accepted: true}
	parents := krt.NewStaticCollection(nil, []translator.RouteParentRefs{{Route: utils.TypedNamespacedName{Kind: gvk.Kind, Namespace: "prod", Name: "smart"}, Refs: []translator.RouteParentReference{ref}}})
	statuses := status.NewStatusCollections([]schema.GroupVersionKind{gvk})
	inputs := translator.RouteContextInputs{Collections: c, ControllerName: "test.io/gw", ParentRefs: parents}
	result := EnterpriseModels(ModelCollectionsConfig{Inputs: inputs, StatusCollections: statuses, KrtOpts: opts})
	require.True(t, result.Resources.WaitUntilSynced(t.Context().Done()))
	require.Len(t, result.Resources.List(), 1)
	require.True(t, result.Resources.List()[0].Resource.GetModelRoute().GetVirtualModel().GetAuto().Targets[0].Invalid)
	q := modelQueue{make(chan modelEvent, 8)}
	statuses.SetQueue(q)
	defer statuses.UnsetQueue()
	select {
	case event := <-q.events:
		require.Equal(t, gvk, event.target.GroupVersionKind)
		desired := event.data.(*modelStatus)
		require.Len(t, desired.Parents, 1)
		rejected := false
		for _, condition := range desired.Parents[0].Conditions {
			if condition.Type == string(gwv1.RouteConditionResolvedRefs) && condition.Status == "False" {
				rejected = true
			}
		}
		require.True(t, rejected)
		cli := fake.NewSimpleDynamicClient(runtime.NewScheme(), raw.DeepCopy())
		EnterpriseModelStatus{Client: cli}.ApplyStatus(t.Context(), event.target, desired)
		require.Len(t, cli.Actions(), 1)
		action := cli.Actions()[0].(clienttesting.PatchAction)
		require.Equal(t, plugins.EnterpriseModelGVR, action.GetResource())
		require.Equal(t, "status", action.GetSubresource())
		require.Contains(t, string(action.GetPatch()), `"resourceVersion":"12"`)
		require.Contains(t, string(action.GetPatch()), `"uid":"one"`)
	case <-time.After(5 * time.Second):
		t.Fatal("no model status queued")
	}
}
