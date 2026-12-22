package enterprise

import (
	"encoding/json"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestPolicyInventory(t *testing.T) {
	client := contractCluster(t)
	ctx := t.Context()
	ns := "agentgateway-system"
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{ns}, "mgmt-cluster"
	api := API{Identity: id, Operator: Operator{Client: client, Namespace: ns}}
	gateway := "gateway.networking.k8s.io"
	ref := func(kind, name string) fields { return fields{"kind": kind, "group": gateway, "name": name} }
	route := ref("HTTPRoute", "chat")
	_, err := api.namespaced(inventory["traffic.route"]).Create(ctx, &object{Object: fields{"apiVersion": gateway + "/v1", "kind": "HTTPRoute", "metadata": fields{"name": "chat"}, "spec": fields{}}}, metav1.CreateOptions{})
	check(t, err)
	for i := range 3 {
		enterprise := i == 1
		name := "basic-auth"
		gvr, kind, target := inventory["traffic.policy"], "AgentgatewayPolicy", ref("Gateway", "missing")
		spec := fields{"traffic": fields{"cors": fields{"allowOrigins": []any{"https://private.example"}}}}
		if enterprise {
			gvr, kind, target = enterprisePolicies, "EnterpriseAgentgatewayPolicy", route
			spec["description"] = "private-description"
			spec["imports"] = []any{fields{"kind": "Secret", "name": "private-import"}}
		}
		spec["targetRefs"] = []any{target}
		if i == 2 {
			name = "mixed"
			spec["targetRefs"] = []any{target, ref("Gateway", "edge")}
		}
		o, err := api.namespaced(gvr).Create(ctx, &object{Object: fields{"apiVersion": gvr.GroupVersion().String(), "kind": kind, "metadata": fields{"name": name}, "spec": spec}}, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		condition := func(key, status, reason string) fields {
			return fields{"type": key, "status": status, "reason": reason, "observedGeneration": o.GetGeneration(), "message": "private-status", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}
		}
		ancestor := func(r fields, status, reason string) fields {
			return fields{"ancestorRef": r, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{condition("Accepted", "True", "Valid"), condition("Attached", status, reason)}}
		}
		ancestors := []any{ancestor(target, "True", "Attached")}
		if !enterprise {
			ancestors = []any{ancestor(fields{"group": "agentgateway.dev", "name": "StatusSummary"}, "False", "Pending")}
		}
		if i == 2 {
			ancestors = append(ancestors, ancestor(ref("Gateway", "edge"), "True", "Attached"))
		}
		o.Object["status"] = fields{"ancestors": ancestors}
		_, err = api.namespaced(gvr).UpdateStatus(ctx, o, metav1.UpdateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	reader := subject{user: "alice", roles: []string{"global.Reader"}}
	for _, fine := range []bool{false, true} {
		id.fine = fine
		local := api
		w := httptest.NewRecorder()
		local.listConfig(ctx, w, "traffic.policy", "", local.managementAccess(ctx, reader))
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "private") || strings.Count(body, "StatusSummary") != 2 || strings.Contains(body, "chat") == fine || strings.Count(body, `"id":"basic-auth"`) != 2 {
			t.Fatal(body)
		}
	}
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"readers"}})
		restricted := *id
		id.fine = false
		other := api
		other.Identity = &restricted
		if out, err := exec.CommandContext(ctx, "node", "policy_inventory.cjs", bearerUI(t, api, token), bearerUI(t, other, token)).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
}

func TestPolicySelectors(t *testing.T) {
	o := &object{}
	o.SetNamespace("red")
	view := policyDetails(o, fields{"targetSelectors": []any{fields{"group": "gateway.networking.k8s.io", "kind": "Gateway", "matchLabels": fields{"app": "edge"}}}}, fields{"ancestors": []any{fields{"ancestorRef": fields{"namespace": "blue", "name": "private", "group": "gateway.networking.k8s.io", "kind": "Gateway"}}}}, visibility{namespaces: []string{"red"}, gateways: true})
	b, _ := json.Marshal(view)
	if !strings.Contains(string(b), "edge") || strings.Contains(string(b), "private") {
		t.Fatal(string(b))
	}
}
