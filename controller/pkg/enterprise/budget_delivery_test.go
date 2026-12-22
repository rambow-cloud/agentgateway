package enterprise

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
)

func TestBudgetDelivery(t *testing.T) {
	ctx := t.Context()
	admin, cfg := contractServer(t)
	client, err := apiclient.New(cfg, "test")
	check(t, err)
	c := &plugins.AgwCollections{Client: client, ControllerName: gatewayController, SystemNamespace: systemNS, KrtOpts: krtutil.NewKrtOptions(ctx.Done(), nil)}
	c.GatewayClasses = krt.NewStaticCollection(nil, []*gwv1.GatewayClass{{Name: "agw", Spec: gwv1.GatewayClassSpec{ControllerName: gwv1.GatewayController(c.ControllerName)}}})
	gw := &gwv1.Gateway{Name: "ingress", Namespace: "team-a", Spec: gwv1.GatewaySpec{GatewayClassName: "agw", Listeners: []gwv1.Listener{{Name: "http", Port: 80, Protocol: gwv1.HTTPProtocolType}}}}
	gateways := krt.NewMutableCollection(nil, []*gwv1.Gateway{gw})
	c.Gateways = gateways.AsCollection()
	c.Namespaces = krt.NewInformer[*core.Namespace](client, c.KrtOpts.ToOptions("namespaces")...)
	refs := plugins.BuildReferenceIndex(nil, nil, plugins.DefaultReferenceTypes(c))
	c.Secrets = krt.NewInformer[*core.Secret](client, c.KrtOpts.ToOptions("secrets")...)
	c.SecretsByNamespace = krt.NewNamespaceIndex(c.Secrets)
	c.ConfigMaps = krt.NewInformer[*core.ConfigMap](client, c.KrtOpts.ToOptions("configmaps")...)
	c.ConfigMapsByNamespace = krt.NewNamespaceIndex(c.ConfigMaps)
	plugin := plugins.NewBudgetPlugin(c, nil)
	_, col := plugin.ContributesPolicies[enterpriseBudgets.GroupVersion().WithKind("EnterpriseAgentgatewayBudget").GroupKind()].Build(plugins.PolicyPluginInput{References: refs})
	go client.RunAndWait(ctx.Done())

	maps := admin.Resource(configMaps).Namespace(systemNS)
	cm, err := maps.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}]"}}}, metav1.CreateOptions{})
	check(t, err)
	p := contractSample(t, "policy")
	p.SetNamespace("team-a")
	selection := fields{"from": "Selector", "selector": fields{"matchLabels": fields{"billing": "true"}}}
	spec := fields{"targetRefs": []any{fields{"group": gatewayGroup, "kind": "Gateway", "name": "ingress", "sectionName": "http"}},
		"traffic": fields{"entBudgetEnforcement": fields{"onNoMatchingBudget": "Block", "discovery": fields{"namespaces": selection}}}}
	p.Object["spec"] = spec
	policies := admin.Resource(enterprisePolicies).Namespace("team-a")
	p, err = policies.Create(ctx, p, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)

	b := contractSample(t, "budget")
	b.SetNamespace("team-b")
	b.Object["spec"] = fields{"budgets": []any{fields{
		"name": "team", "subject": fields{"group": "platform"}, "limit": fields{"unit": "Tokens", "amount": int64(100)},
		"window": fields{"unit": "Month", "alignment": "Calendar", "timeZone": "America/Los_Angeles"}, "onBudgetExceeded": "Block",
	}}}
	resources := admin.Resource(enterpriseBudgets).Namespace("team-b")
	b, err = resources.Create(ctx, b, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	wait := func(count int, disabled bool) *api.Policy {
		t.Helper()
		var result *api.Policy
		eventually(t, func() bool {
			list := col.List()
			if len(list) != 1 {
				return false
			}
			require.Equal(t, "team-a", list[0].Gateway.Namespace)
			result = list[0].Policy
			s := result.GetTraffic().GetBudgetEnforcement()
			return s != nil && len(s.Entries) == count && s.Disabled == disabled && s.BlockUnmatched != disabled
		})
		return result
	}
	wait(0, false)
	ns, err := admin.Resource(namespaceResource).Get(ctx, "team-b", metav1.GetOptions{})
	check(t, err)
	label := func(value string) {
		labels := ns.GetLabels()
		labels["billing"] = value
		ns.SetLabels(labels)
		ns, err = admin.Resource(namespaceResource).Update(ctx, ns, metav1.UpdateOptions{})
		check(t, err)
	}
	label("true")
	before := wait(1, false)
	entry := before.GetTraffic().GetBudgetEnforcement().Entries[0]
	require.Equal(t, "team-b/team-budgets/team", entry.Name)
	require.Equal(t, "America/Los_Angeles", entry.GetTimeZone())
	require.Equal(t, int64(100), entry.Amount)
	gateways.DeleteObject("team-a/ingress")
	eventually(t, func() bool { return len(col.List()) == 0 })
	gateways.UpdateObject(gw)
	wait(1, false)
	withoutListener := gw.DeepCopy()
	withoutListener.Spec.Listeners = nil
	gateways.UpdateObject(withoutListener)
	eventually(t, func() bool { return len(col.List()) == 0 })
	gateways.UpdateObject(gw)
	wait(1, false)
	label("false")
	after := wait(0, false)
	label("true")
	wait(1, false)
	// Delete and recreate the same key. A late delete or write against the
	// original UID/resourceVersion must not withdraw the replacement.
	old := b.DeepCopy()
	uid := old.GetUID()
	remove := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	check(t, resources.Delete(ctx, b.GetName(), remove))
	wait(0, false)
	b.SetUID("")
	b.SetResourceVersion("")
	objects(b.Object["spec"].(fields), "budgets")[0]["limit"].(fields)["amount"] = int64(200)
	b, err = resources.Create(ctx, b, metav1.CreateOptions{})
	check(t, err)
	require.NotEqual(t, uid, b.GetUID())
	require.True(t, apierrors.IsConflict(resources.Delete(ctx, b.GetName(), remove)))
	_, err = resources.Update(ctx, old, metav1.UpdateOptions{})
	require.True(t, apierrors.IsConflict(err))
	require.Equal(t, int64(200), wait(1, false).GetTraffic().GetBudgetEnforcement().Entries[0].Amount)
	// One unresolved definition excludes every entry of this budget.
	invalid := objects(b.Object["spec"].(fields), "budgets")[0]
	b.Object["spec"].(fields)["budgets"] = []any{invalid, fields{"name": "other", "subject": fields{"dept": "sales"}, "limit": fields{"unit": "Tokens", "amount": int64(100)}, "window": fields{"unit": "Day"}, "onBudgetExceeded": "Audit"}}
	_, err = resources.Update(ctx, b, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	wait(0, false)
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}, {id: dept, expression: apiKey.dept}]"}
	cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	wait(2, false)
	valid := cm.DeepCopy()
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: [{id: group, expression: apiKey.group}, {id: dept, expression: 'jwt.'}]"}
	cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	wait(0, false)
	// Missing or unparsable dimensions fail open. Do not turn a configuration
	// error into a no-match denial or reuse a stale budget snapshot.
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: ["}
	cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	wait(0, true)
	cm.Object["data"] = valid.Object["data"]
	cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	wait(2, false)
	check(t, maps.Delete(ctx, cm.GetName(), metav1.DeleteOptions{}))
	wait(0, true)
	valid.SetResourceVersion("")
	valid.SetUID("")
	_, err = maps.Create(ctx, valid, metav1.CreateOptions{})
	check(t, err)
	wait(2, false)
	p.Object["spec"].(fields)["traffic"] = fields{"authorization": fields{"action": "Require", "roles": fields{"anyOf": []any{"member"}}}}
	p, err = policies.Update(ctx, p, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	wait(0, true)

	// Select a set by its label (not its Secret name) in the policy namespace.
	const labelKey = "agentgateway.solo.io/virtual-key-set"
	keys := admin.Resource(secrets).Namespace("team-a")
	secret := &object{Object: fields{"apiVersion": "v1", "kind": "Secret", "metadata": fields{"name": "llm-api-keys", "labels": fields{labelKey: "demo"}}, "type": "Opaque", "stringData": fields{
		"alice": `{"key":"test-virtual-key","metadata":{"id":"alice","user":"alice","group":"platform"}}`,
		"bob":   `{"key":"test-virtual-key-b","metadata":{"id":"bob","user":"bob","group":"sales","team":"current","custom":{"team":"old","department":"west"}}}`,
	}}}
	_, err = admin.Resource(secrets).Namespace("team-b").Create(ctx, secret.DeepCopy(), metav1.CreateOptions{})
	check(t, err)
	secret, err = keys.Create(ctx, secret, metav1.CreateOptions{})
	check(t, err)
	p.Object["spec"].(fields)["traffic"] = contractSample(t, "policy").Object["spec"].(fields)["traffic"]
	p, err = policies.Update(ctx, p, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	waitAuth := func(count, policies int) *api.Policy {
		t.Helper()
		var result *api.Policy
		eventually(t, func() bool {
			list := col.List()
			if len(list) != policies {
				return false
			}
			for _, r := range list {
				if auth := r.Policy.GetTraffic().GetApiKeyAuth(); auth != nil && len(auth.ApiKeys) == count {
					require.Equal(t, api.TrafficPolicySpec_APIKey_STRICT, auth.Mode)
					require.Equal(t, "EnterpriseAgentgatewayPolicy", r.Policy.Name.Kind)
					result = r.Policy
					return true
				}
			}
			return false
		})
		return result
	}
	auth := waitAuth(2, 2)
	for i, id := range []string{"alice", "bob"} {
		user := auth.GetTraffic().GetApiKeyAuth().ApiKeys[i]
		require.Empty(t, user.Key)
		require.NotEmpty(t, user.KeyHash)
		require.Equal(t, id, user.Metadata.AsMap()["id"])
		require.Equal(t, id, user.Metadata.AsMap()["user"])
	}
	// The CRD accepts In with no values, but Kubernetes cannot evaluate it.
	invalidSelector := fields{"matchExpressions": []any{fields{"key": "team", "operator": "In", "values": []any{}}}}
	p.Object["spec"].(fields)["traffic"].(fields)["entBudgetEnforcement"] = fields{"discovery": fields{"namespaces": fields{"from": "Selector", "selector": invalidSelector}}}
	p, err = policies.Update(ctx, p, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	withInvalidDiscovery := waitAuth(2, 1)
	secret.SetLabels(map[string]string{labelKey: "other"})
	secret, err = keys.Update(ctx, secret, metav1.UpdateOptions{})
	check(t, err)
	revoked := waitAuth(0, 1)
	secret.SetLabels(map[string]string{labelKey: "demo"})
	delete(secret.Object["data"].(fields), "alice")
	secret, err = keys.Update(ctx, secret, metav1.UpdateOptions{})
	check(t, err)
	remaining := waitAuth(1, 1)
	require.Equal(t, "bob", remaining.GetTraffic().GetApiKeyAuth().ApiKeys[0].Metadata.AsMap()["id"])
	// Issue through the same management API used by the browser. Never log the response.
	issuer, id := testIdentity(t)
	id.cluster = "local"
	id.namespaces = []string{"team-a"}
	console := API{Operator: Operator{Client: admin, Namespace: "team-a"}, Identity: id, CostManagement: true}
	change := keyChange{Actor: "root", Namespace: "team-a", Cluster: "local", KeySet: secret.GetName(), ID: "new-key", Metadata: map[string]string{"user": "alice", "group": "platform"}}
	write := func(method, version string, status int) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(change)
		check(t, err)
		req := httptest.NewRequest(method, "/api/config/virtual-keys", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+issuer.sign(fields{"preferred_username": "root", "Groups": []string{"admins"}}))
		if version != "" {
			req.Header.Set("If-Match", version)
		}
		w := httptest.NewRecorder()
		console.ServeHTTP(w, req)
		require.Equal(t, status, w.Code)
		return w
	}
	issue := func() string {
		t.Helper()
		var issued struct{ Key string }
		check(t, json.Unmarshal(write("POST", "", 200).Body.Bytes(), &issued))
		return issued.Key
	}
	// Update Bob in place before growing the set. Both following snapshots
	// must carry migrated metadata and still accept his original credential.
	original := change
	change.ID, change.Metadata, change.IDs = "", nil, []string{"bob"}
	write("PATCH", secret.GetResourceVersion(), 204)
	change = original
	alice := issue()
	change.ID = "second"
	change.Metadata = map[string]string{"user": "carol", "group": "finance"}
	carol := issue()
	added := waitAuth(3, 1)
	users := map[string]any{}
	for _, key := range added.GetTraffic().GetApiKeyAuth().ApiKeys {
		meta := key.Metadata.AsMap()
		users[meta["id"].(string)] = meta["user"]
		if meta["id"] == "bob" {
			require.Equal(t, "current", meta["team"])
			require.Equal(t, "west", meta["department"])
			require.Equal(t, "old", meta["custom"].(fields)["team"])
		}
		if meta["id"] == "second" {
			require.Equal(t, "finance", meta["group"])
		}
	}
	require.Equal(t, map[string]any{"new-key": "alice", "second": "carol", "bob": "bob"}, users)
	change.ID = "new-key"
	current, err := keys.Get(ctx, secret.GetName(), metav1.GetOptions{})
	check(t, err)
	write("DELETE", current.GetResourceVersion(), 204)
	deleted := waitAuth(2, 1)
	// A stale confirmation must not revoke a replacement using the same ID.
	write("DELETE", current.GetResourceVersion(), 403)
	change.Metadata = original.Metadata
	replacement := issue()
	reissued := waitAuth(3, 1)
	write("DELETE", current.GetResourceVersion(), 409)
	latest, err := keys.Get(ctx, secret.GetName(), metav1.GetOptions{})
	check(t, err)
	require.Len(t, latest.Object["data"], 3)
	write("DELETE", latest.GetResourceVersion(), 204)
	removedAgain := waitAuth(2, 1)

	// A digest can move to a label-selected ConfigMap. A raw entry cannot.
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("test-virtual-key")))
	encoded, err := json.Marshal(fields{"keyHash": digest, "metadata": fields{"id": "alice", "user": "alice"}})
	check(t, err)
	legacy := &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": "legacy", "labels": fields{labelKey: "hashed"}}, "data": fields{"alice": string(encoded), "invalid": `{"key":"test-raw-rejected"}`}}}
	_, err = admin.Resource(configMaps).Namespace("team-a").Create(ctx, legacy, metav1.CreateOptions{})
	check(t, err)
	p.Object["spec"].(fields)["traffic"] = fields{"apiKeyAuthentication": fields{"mode": "Strict", "configMapSelector": fields{"matchLabels": fields{labelKey: "hashed"}}}, "entBudgetEnforcement": fields{}}
	_, err = policies.Update(ctx, p, metav1.UpdateOptions{FieldValidation: "Strict"})
	check(t, err)
	migrated := waitAuth(1, 2)
	hash := migrated.GetTraffic().GetApiKeyAuth().ApiKeys[0]
	require.Empty(t, hash.Key)
	require.Equal(t, digest, hash.KeyHash)
	t.Setenv("BUDGET_BACKEND", "postgres")
	exerciseProxy(t, []*api.Policy{auth, before}, []*api.Policy{auth, after}, true)
	runProxy(t, []*api.Policy{auth}, nil, false, func(p proxyProbe) {
		require.Equal(t, 200, p.post("test-virtual-key"))
		p.install([]*api.Policy{withInvalidDiscovery})
		require.Equal(t, 401, p.post(""))
		require.Equal(t, 200, p.post("test-virtual-key-b"))
		p.install([]*api.Policy{remaining})
		require.Equal(t, 401, p.post("test-virtual-key"))
		require.Equal(t, 200, p.post("test-virtual-key-b"))
		p.install([]*api.Policy{revoked})
		require.Equal(t, 401, p.post("test-virtual-key-b"))
		p.install([]*api.Policy{added})
		require.Equal(t, 200, p.post(alice))
		require.Equal(t, 200, p.post(carol))
		p.install([]*api.Policy{deleted})
		require.Equal(t, 200, p.post(carol))
		require.Equal(t, 401, p.post(alice))
		require.Equal(t, 200, p.post("test-virtual-key-b"))
		p.install([]*api.Policy{reissued})
		require.Equal(t, 401, p.post(alice))
		require.Equal(t, 200, p.post(replacement))
		p.install([]*api.Policy{removedAgain})
		require.Equal(t, 401, p.post(replacement))
		require.Equal(t, 200, p.post(carol))
		p.install([]*api.Policy{migrated})
		require.Equal(t, 200, p.post("test-virtual-key"))
		require.Equal(t, 401, p.post("test-raw-rejected"))
		require.Equal(t, 401, p.post("test-virtual-key-b"))
		require.Equal(t, int32(10), p.calls.Load())
	})
}
