package syncer

import (
	"context"
	"encoding/json"

	"istio.io/istio/pkg/kube/krt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	agwir "github.com/agentgateway/agentgateway/controller/pkg/agentgateway/ir"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/translator"
	"github.com/agentgateway/agentgateway/controller/pkg/syncer/status"
)

// Bind status writes to the source object's revision. A same-name OSS
// AgentgatewayModel has an independent status, policy and xDS identity.
type modelStatus struct {
	UID     types.UID
	Version string
	Parents []gwv1.RouteParentStatus
}

func EnterpriseModels(cfg ModelCollectionsConfig) ModelCollections {
	opts := cfg.KrtOpts
	opts.Debugger = nil
	c := cfg.Inputs.Collections
	source := c.ModelSources[plugins.EnterpriseModelGVK.GroupKind()]
	live := func(raw *unstructured.Unstructured) modelStatus {
		m, _, _ := plugins.ProjectModel(raw)
		return modelStatus{raw.GetUID(), raw.GetResourceVersion(), m.Status.Parents}
	}
	statuses, resources := krt.NewStatusManyCollection(c.EnterpriseModels, func(ctx krt.HandlerContext, raw *unstructured.Unstructured) (*modelStatus, []agwir.AgwResource) {
		m, _, valid := plugins.ProjectModel(raw)
		if raw.GetDeletionTimestamp() != nil {
			return nil, nil
		}
		if !valid {
			// Retain the parent references for diagnostics but publish no backend.
			m.Spec.Provider = nil
			m.Spec.VirtualModel = nil
			m.Spec.Policies = nil
		}
		desired, resources := translator.TranslateModel(cfg.Inputs.WithCtx(ctx), m)
		parents := mergeRouteParentStatuses(cfg.Inputs.ControllerName, m.Status.Parents, desired.Parents)
		return &modelStatus{raw.GetUID(), raw.GetResourceVersion(), parents}, resources
	}, opts.ToOptions("translator/EnterpriseAgentgatewayModels")...)
	status.RegisterStatus(cfg.StatusCollections, statuses, live)
	attachments, ancestors := translator.ModelReferences(cfg.Inputs, source.Models, source.GVK, opts)
	return ModelCollections{Resources: resources, Attachments: attachments, Ancestors: ancestors}
}

type EnterpriseModelStatus struct{ Client dynamic.Interface }

func (s EnterpriseModelStatus) ApplyStatus(ctx context.Context, resource status.Resource, obj any) {
	desired, ok := obj.(*modelStatus)
	if !ok || desired == nil || desired.UID == "" || desired.Version == "" {
		return
	}
	parents := desired.Parents
	if parents == nil {
		parents = []gwv1.RouteParentStatus{}
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": desired.UID, "resourceVersion": desired.Version},
		"status":   map[string]any{"parents": parents},
	})
	if err != nil {
		return
	}
	cli := s.Client.Resource(plugins.EnterpriseModelGVR).Namespace(resource.Namespace)
	err = retry.OnError(retry.DefaultRetry, func(err error) bool { return ctx.Err() == nil }, func() error {
		_, err := cli.Patch(ctx, resource.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
		return err
	})
	if err != nil {
		logger.Warn("could not update EnterpriseAgentgatewayModel status", "resource", resource.NamespacedName.String())
	}
}
