package enterprise

import (
	"fmt"
	"strings"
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
	model := contractSample(t, "model")
	model.Object["spec"].(fields)["policies"] = fields{"authorization": fields{
		"action": "Require", "roles": fields{"anyOf": []any{"ai-user"}},
		"policy": fields{"matchExpressions": []any{"request.method == 'POST'"}}}}
	model, err = admin.Resource(enterpriseModels).Namespace(systemNS).Create(ctx, model, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	projected, _, ok := plugins.ProjectModel(model)
	require.True(t, ok)
	modelRules := krt.NewCollection(krt.NewStaticCollection(nil, []*object{model}), func(h krt.HandlerContext, _ *object) *plugins.AgwPolicy {
		rbac, err := c.ModelAuthorization(h, projected)
		if err != nil {
			t.Errorf("model authorization: %v", err)
			return nil
		}
		return &plugins.AgwPolicy{Policy: &api.Policy{Key: "model", Kind: &api.Policy_Traffic{Traffic: &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_Authorization{Authorization: rbac}}}}}
	}, c.KrtOpts.ToOptions("test/model-roles")...)
	go client.RunAndWait(ctx.Done())
	maps := admin.Resource(configMaps).Namespace(systemNS)
	cm, err := maps.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}]"}}}, metav1.CreateOptions{})
	check(t, err)
	bindings := admin.Resource(trafficBindings)
	binding, err := bindings.Create(ctx, contractSample(t, "role"), metav1.CreateOptions{})
	check(t, err)
	wait := func(subjects int) (*api.Policy, *api.TrafficPolicySpec_RBAC) {
		var modelRule *api.TrafficPolicySpec_RBAC
		t.Helper()
		var policy *api.Policy
		eventually(t, func() bool {
			rules := modelRules.List()
			if len(rules) != 1 {
				return false
			}
			modelRule = rules[0].Policy.GetTraffic().GetAuthorization()
			require.Equal(t, []string{"ent.has_role(\"ai-user\") && (request.method == 'POST'\n)"}, modelRule.Require)
			if got := modelRule.GetRoleBindings().GetBindings(); (subjects == 0 && len(got) != 0) || (subjects > 0 && (len(got) != 1 || len(got[0].Subjects) != subjects)) {
				return false
			}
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
		return policy, modelRule
	}
	before, allow := wait(1)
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
	after, revoked := wait(0)
	auth := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","name":{"kind":"AgentgatewayPolicy","namespace":"red","name":"auth"},"traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[{"key":"test-virtual-key","metadata":{"group":"platform"}},{"key":"test-virtual-key-admin","metadata":{"group":"global.Admin","roles":["global.Admin"]}}]}}}`), auth))
	modelRoute := func(rule *api.TrafficPolicySpec_RBAC) string {
		raw, err := protojson.Marshal(rule)
		check(t, err)
		return fmt.Sprintf(`{"modelRoute":{"key":"red/mini","listenerKey":"red/ingress.http","routerKey":"red/router","match":{"model":"gpt-4o-mini"},"authorization":%s,"concreteModel":{"modelVisibility":"PUBLIC","backend":{"backend":"red/model"}}}}`, raw)
	}
	runProxy(t, []*api.Policy{auth}, nil, false, func(p proxyProbe) {
		// A management role label does not grant the ai-user traffic role.
		require.Equal(t, 403, p.post("test-virtual-key-admin"))
		require.Zero(t, p.calls.Load())
		require.Equal(t, 200, p.post("test-virtual-key"))
		for _, rule := range []*api.TrafficPolicySpec_RBAC{revoked, allow} {
			r := &api.Resource{}
			check(t, protojson.Unmarshal([]byte(modelRoute(rule)), r))
			p.update("model", r)
			if rule == revoked {
				require.Equal(t, 403, p.post("test-virtual-key"))
				require.Equal(t, int32(1), p.calls.Load())
			} else {
				require.Equal(t, 200, p.post("test-virtual-key"))
			}
		}
	}, func(resources map[string]string) {
		resources["route"] = strings.Replace(resources["route"], "red/model", "red/router", 1)
		resources["router"] = `{"backend":{"key":"red/router","name":{"name":"router","namespace":"red"},"modelRouter":{"routerKey":"red/router"}}}`
		resources["model"] = modelRoute(allow)
	})
	checkMCPRoles(t, auth, allow.RoleBindings, revoked.RoleBindings)
	exerciseProxy(t, []*api.Policy{auth, before}, []*api.Policy{auth, after}, false)
}
