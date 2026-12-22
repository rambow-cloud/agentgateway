package plugins

import (
	"bytes"
	"encoding/json"
	"fmt"

	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/utils"
)

var EnterpriseBackendGVK = nativeGV.WithKind("EnterpriseAgentgatewayBackend")

// Never translate an enterprise backend by dropping an unknown policy or by
// looking up a same-named OSS resource. Only project the common schema.
func projectBackend(raw *nativeObject) *agentgateway.AgentgatewayBackend {
	if raw.GetDeletionTimestamp() != nil {
		return nil
	}
	b := &agentgateway.AgentgatewayBackend{TypeMeta: metav1.TypeMeta{APIVersion: raw.GetAPIVersion(), Kind: raw.GetKind()}}
	meta, ok := raw.Object["metadata"].(map[string]any)
	if !ok || runtime.DefaultUnstructuredConverter.FromUnstructured(meta, &b.ObjectMeta) != nil {
		return nil
	}
	data, err := json.Marshal(raw.Object["spec"])
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&b.Spec) != nil {
		return nil
	}
	return b
}

func (c *AgwCollections) watchEnterpriseBackends(filter kclient.Filter) {
	opts := c.KrtOpts
	opts.Debugger = nil
	inf := kclient.NewDelayedInformer[*nativeObject](c.Client, nativeGV.WithResource("enterpriseagentgatewaybackends"), kubetypes.DynamicInformer, filter)
	raw := krt.WrapClient(inf, opts.ToOptions("informer/EnterpriseAgentgatewayBackends")...)
	c.EnterpriseBackends = krt.NewCollection(raw, func(_ krt.HandlerContext, o *nativeObject) **agentgateway.AgentgatewayBackend {
		b := projectBackend(o)
		if b == nil {
			return nil
		}
		return &b
	}, opts.ToOptions("backends/EnterpriseProjection")...)
	c.EnterpriseBackendsByNamespace = krt.NewNamespaceIndex(c.EnterpriseBackends)
}

func resolveEnterpriseBackend(ctx krt.HandlerContext, c *AgwCollections, ns string, name gwv1.ObjectName) (*api.BackendReference, error) {
	ref := &api.BackendReference{}
	if c.EnterpriseBackends == nil {
		return ref, &BackendReferenceError{Reason: BackendReferenceErrorReasonInvalidKind, Message: "enterprise backends disabled"}
	}
	key := ns + "/" + string(name)
	if !ResourceExists(ctx, c.EnterpriseBackends, key) {
		return ref, &BackendReferenceError{Reason: BackendReferenceErrorReasonBackendNotFound, Message: fmt.Sprintf("EnterpriseAgentgatewayBackend %s unavailable", key)}
	}
	ref.Kind = &api.BackendReference_Backend{Backend: utils.InternalTypedBackendKey(EnterpriseBackendGVK.Group, EnterpriseBackendGVK.Kind, ns, string(name))}
	return ref, nil
}
