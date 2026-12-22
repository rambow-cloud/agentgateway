package enterprise

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"istio.io/istio/pkg/kube/krt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
)

func TestTrafficRoleDelivery(t *testing.T) {
	ctx := t.Context()
	admin, cfg := contractServer(t)
	client, err := apiclient.New(cfg, "test")
	check(t, err)
	c := &plugins.AgwCollections{Client: client, ControllerName: "agentgateway.dev/agentgateway", SystemNamespace: systemNS, KrtOpts: krtutil.NewKrtOptions(ctx.Done(), nil)}
	c.GatewayClasses = krt.NewStaticCollection(nil, []*gwv1.GatewayClass{{Name: "agw", Spec: gwv1.GatewayClassSpec{ControllerName: gwv1.GatewayController(c.ControllerName)}}})
	var gateways []*gwv1.Gateway
	for _, ns := range []string{"team-a", "team-b"} {
		gateways = append(gateways, &gwv1.Gateway{Name: "ingress", Namespace: ns, Spec: gwv1.GatewaySpec{GatewayClassName: "agw"}})
		p := contractSample(t, "policy")
		p.SetNamespace(ns)
		p.Object["spec"] = fields{
			"targetRefs": []any{fields{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "ingress"}},
			"traffic":    fields{"authorization": fields{"action": "Require", "roles": fields{"anyOf": []any{"ai-user"}}}},
		}
		_, err = admin.Resource(enterprisePolicies).Namespace(ns).Create(ctx, p, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	c.Gateways = krt.NewStaticCollection(nil, gateways)
	refs := plugins.BuildReferenceIndex(nil, nil, plugins.DefaultReferenceTypes(c))
	plugin := plugins.NewTrafficRolePlugin(c)
	_, col := plugin.ContributesPolicies[enterprisePolicies.GroupVersion().WithKind("EnterpriseAgentgatewayPolicy").GroupKind()].Build(plugins.PolicyPluginInput{References: refs})
	go client.RunAndWait(ctx.Done())
	maps := admin.Resource(configMaps).Namespace(systemNS)
	cm, err := maps.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}]"}}}, metav1.CreateOptions{})
	check(t, err)
	bindings := admin.Resource(trafficBindings)
	binding, err := bindings.Create(ctx, contractSample(t, "role"), metav1.CreateOptions{})
	check(t, err)
	wait := func(subjects int) *api.Policy {
		t.Helper()
		var policy *api.Policy
		eventually(t, func() bool {
			entries := col.List()
			if len(entries) != 2 {
				return false
			}
			for _, entry := range entries {
				if entry.Gateway.Namespace == "team-a" {
					policy = entry.Policy
				}
				p := entry.Policy
				require.Equal(t, entry.Gateway.Namespace, p.Name.Namespace)
				require.Equal(t, "EnterpriseAgentgatewayPolicy", p.Name.Kind)
				r := p.GetTraffic().GetAuthorization()
				require.Equal(t, []string{`ent.has_role("ai-user")`}, r.Require)
				require.NotNil(t, r.RoleBindings)
				grants := r.RoleBindings.Bindings
				if subjects == 0 {
					if len(grants) != 0 {
						return false
					}
					continue
				}
				if len(grants) != 1 || len(grants[0].Subjects) != subjects {
					return false
				}
				require.Equal(t, []string{"ai-user"}, grants[0].Roles)
			}
			return true
		})
		require.NotNil(t, policy)
		return policy
	}
	before := wait(1)
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}, {id: user, expression: apiKey.user}]"}
	_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	wait(2)
	binding.Object["spec"].(fields)["roles"] = []any{"ai-admin"}
	binding, err = bindings.Update(ctx, binding, metav1.UpdateOptions{})
	check(t, err)
	wait(0)
	binding.Object["spec"].(fields)["roles"] = []any{"ai-user"}
	_, err = bindings.Update(ctx, binding, metav1.UpdateOptions{})
	check(t, err)
	wait(2)
	check(t, bindings.Delete(ctx, binding.GetName(), metav1.DeleteOptions{}))
	after := wait(0)
	auth := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","name":{"kind":"AgentgatewayPolicy","namespace":"red","name":"auth"},"traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[{"key":"test-virtual-key","metadata":{"group":"platform"}}]}}}`), auth))
	exerciseProxy(t, []*api.Policy{auth, before}, []*api.Policy{auth, after}, false)
}
