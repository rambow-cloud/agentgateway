package plugins

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/google/cel-go/common/ast"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
)

var EnterpriseModelGVK = nativeGV.WithKind("EnterpriseAgentgatewayModel")
var EnterpriseModelGVR = nativeGV.WithResource("enterpriseagentgatewaymodels")

type AutoRouting struct {
	Select  string                              `json:"select"`
	Targets []agentgateway.ModelTargetReference `json:"targets"`
}

// Decode common model fields strictly. Unsupported enterprise policies must
// never become a callable model with authentication or authorization omitted.
func ProjectModel(raw *nativeObject) (*agentgateway.AgentgatewayModel, *AutoRouting, bool) {
	m := &agentgateway.AgentgatewayModel{TypeMeta: metav1.TypeMeta{APIVersion: raw.GetAPIVersion(), Kind: raw.GetKind()}}
	meta, ok := raw.Object["metadata"].(map[string]any)
	if !ok || runtime.DefaultUnstructuredConverter.FromUnstructured(meta, &m.ObjectMeta) != nil {
		return m, nil, false
	}
	if status, ok := raw.Object["status"].(map[string]any); ok {
		if runtime.DefaultUnstructuredConverter.FromUnstructured(status, &m.Status) != nil {
			return m, nil, false
		}
	}
	var spec struct {
		agentgateway.AgentgatewayModelSpec
		Virtual *struct {
			agentgateway.VirtualModel
			Auto *AutoRouting `json:"auto"`
		} `json:"virtualModel"`
	}
	source, _, err := unstructured.NestedMap(raw.Object, "spec")
	if err != nil {
		return m, nil, false
	}
	if auth, ok, err := unstructured.NestedMap(source, "policies", "authorization"); err != nil {
		return m, nil, false
	} else if ok {
		if roles, found, err := unstructured.NestedMap(auth, "roles"); err != nil {
			return m, nil, false
		} else if found {
			names, _, err := unstructured.NestedStringSlice(roles, "anyOf")
			if err != nil || len(roles) != 1 || len(names) == 0 {
				return m, nil, false
			}
			refs := roleReferences{names: sets.New[string]()}
			refs.project(auth)
			_ = unstructured.SetNestedMap(source, auth, "policies", "authorization")
		}
	}
	data, err := json.Marshal(source)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&spec) != nil {
		m.Spec.ParentRefs = spec.ParentRefs
		return m, nil, false
	}
	m.Spec = spec.AgentgatewayModelSpec
	if spec.Virtual == nil {
		return m, nil, m.Spec.Provider != nil
	}
	m.Spec.VirtualModel = &spec.Virtual.VirtualModel
	auto := spec.Virtual.Auto
	if auto != nil && (auto.Select != "Top" || len(auto.Targets) < 1 || len(auto.Targets) > 10) {
		return m, nil, false
	}
	return m, auto, m.Spec.Provider == nil
}

func (c *AgwCollections) watchEnterpriseModels(filter kclient.Filter) {
	opts := c.KrtOpts
	opts.Debugger = nil
	inf := kclient.NewDelayedInformer[*nativeObject](c.Client, EnterpriseModelGVR, kubetypes.DynamicInformer, filter)
	c.EnterpriseModels = krt.WrapClient(inf, opts.ToOptions("informer/EnterpriseAgentgatewayModels")...)
	projected := krt.NewCollection(c.EnterpriseModels, func(_ krt.HandlerContext, raw *nativeObject) **agentgateway.AgentgatewayModel {
		if raw.GetDeletionTimestamp() != nil {
			return nil
		}
		model, _, valid := ProjectModel(raw)
		if !valid {
			return nil
		}
		return &model
	}, opts.ToOptions("models/EnterpriseAgentgatewayModels")...)
	c.ModelSources = map[schema.GroupKind]ModelSource{EnterpriseModelGVK.GroupKind(): {GVK: EnterpriseModelGVK, Models: projected}}
}

// Resolve roles in the translating collection, so changes to bindings or dimensions
// regenerate both direct model routes and embedded failover providers.
func (c *AgwCollections) ModelAuthorization(ctx krt.HandlerContext, m *agentgateway.AgentgatewayModel) (*api.TrafficPolicySpec_RBAC, error) {
	auth := m.Spec.Policies.Authorization
	out, err := TranslateAuthorization(auth)
	if err != nil || m.GroupVersionKind() != EnterpriseModelGVK {
		return out, err
	}
	refs := roleReferences{names: sets.New[string]()}
	for _, expr := range auth.Policy.MatchExpressions {
		parsed, issues := celEnv.Parse(string(expr))
		if issues.Err() != nil {
			return nil, issues.Err()
		}
		ast.PreOrderVisit(parsed.NativeRep().Expr(), ast.NewExprVisitor(refs.inspect))
	}
	if refs.dynamic || len(refs.names) > 0 {
		if c == nil || c.trafficRoles == nil {
			return nil, fmt.Errorf("enterprise model authorization requires traffic roles")
		}
		out.RoleBindings = c.trafficRoles(ctx, refs)
	}
	return out, nil
}
