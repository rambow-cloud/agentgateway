package deployer

import (
	"bytes"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
)

func enterpriseReference(group gwv1.Group, kind gwv1.Kind) bool {
	return group == "enterpriseagentgateway.solo.io" && kind == "EnterpriseAgentgatewayParameters"
}

func (g *agentgatewayParametersHelmValuesGenerator) enterpriseParameters(name, namespace string, class bool) (*agentgateway.AgentgatewayParameters, error) {
	if g.inputs == nil || g.inputs.AgwCollections == nil || g.inputs.AgwCollections.EnterpriseParameters == nil {
		return nil, fmt.Errorf("EnterpriseAgentgatewayParameters discovery unavailable")
	}
	obj := g.inputs.AgwCollections.EnterpriseParameters.Get(name, namespace)
	if obj == nil || obj.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("EnterpriseAgentgatewayParameters %s/%s not found", namespace, name)
	}
	return proxyParameters(obj, class)
}

// Project only proxy settings. The class-wide extension configuration must
// neither reach proxy overlays nor be overridden by a Gateway owner.
func proxyParameters(obj *unstructured.Unstructured, class bool) (*agentgateway.AgentgatewayParameters, error) {
	ns, name := obj.GetNamespace(), obj.GetName()
	spec, ok, err := unstructured.NestedMap(obj.Object, "spec")
	if !ok || err != nil {
		return nil, fmt.Errorf("invalid EnterpriseAgentgatewayParameters %s/%s", ns, name)
	}
	if _, present := spec["sharedExtensions"]; present && !class {
		return nil, fmt.Errorf("EnterpriseAgentgatewayParameters %s/%s: sharedExtensions requires a GatewayClass reference", ns, name)
	}
	delete(spec, "sharedExtensions")
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid EnterpriseAgentgatewayParameters %s/%s", ns, name)
	}
	out := &agentgateway.AgentgatewayParameters{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&out.Spec) != nil {
		// Never include rawConfig or env values in status errors.
		return nil, fmt.Errorf("unsupported proxy configuration in EnterpriseAgentgatewayParameters %s/%s", ns, name)
	}
	return out, nil
}
