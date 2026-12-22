package plugins

import (
	"bytes"
	"encoding/json"

	"github.com/google/cel-go/common/ast"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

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
	data, err := json.Marshal(raw.Object["spec"])
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&spec) != nil {
		m.Spec.ParentRefs = spec.ParentRefs
		return m, nil, false
	}
	m.Spec = spec.AgentgatewayModelSpec
	// Only traffic-policy authorization receives a role-binding snapshot.
	// A model Deny expression evaluated without one could silently allow.
	if policies := m.Spec.Policies; policies != nil && policies.Authorization != nil {
		for _, expr := range policies.Authorization.Policy.MatchExpressions {
			parsed, issues := celEnv.Parse(string(expr))
			if issues.Err() != nil {
				return m, nil, false
			}
			needsRoles := false
			ast.PreOrderVisit(parsed.NativeRep().Expr(), ast.NewExprVisitor(func(node ast.Expr) { needsRoles = needsRoles || roleCall(node) }))
			if needsRoles {
				return m, nil, false
			}
		}
	}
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
