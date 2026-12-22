package enterprise

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestDestinationsAndListeners(t *testing.T) {
	client := contractCluster(t)
	ctx := t.Context()
	ns := "agentgateway-system"
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{ns}, "mgmt-cluster"
	api := API{Identity: id, Operator: Operator{Client: client, Namespace: ns}}
	create := func(gvr schema.GroupVersionResource, kind string, body fields) *object {
		t.Helper()
		o := &object{Object: body}
		o.SetName("chat")
		o.SetNamespace(ns)
		o.SetKind(kind)
		o.SetAPIVersion(gvr.GroupVersion().String())
		obj, err := api.namespaced(gvr).Create(ctx, o, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		return obj
	}
	list := func(kind string) string {
		w := httptest.NewRecorder()
		api.listConfig(ctx, w, kind, "", subject{user: "alice", roles: []string{"global.Reader"}}.coarse(false, false))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		return w.Body.String()
	}
	create(services, "Service", fields{"spec": fields{"ports": []any{fields{"port": int64(443)}}}})
	create(endpointSlices, "EndpointSlice", fields{"metadata": fields{"labels": fields{"kubernetes.io/service-name": "chat"}}, "addressType": "IPv4", "ports": []any{fields{"port": int64(8443)}}, "endpoints": []any{
		fields{"addresses": []any{"192.0.2.10"}, "conditions": fields{"ready": true}, "nodeName": "private-node"}, fields{"addresses": []any{"192.0.2.11"}, "conditions": fields{"ready": false}},
	}})
	create(enterpriseBackends, "EnterpriseAgentgatewayBackend", fields{"spec": fields{"static": fields{"host": "chat.example.test", "port": int64(443)}}})
	create(inventory["llm.provider"], "AgentgatewayBackend", fields{"spec": fields{"ai": fields{"provider": fields{"openai": fields{"model": "chat"}}}}})
	body := list("llm.provider")
	for _, want := range []string{"192.0.2.10", "192.0.2.11", "chat.example.test", "AgentgatewayBackend", "EnterpriseAgentgatewayBackend", "Service"} {
		if !strings.Contains(body, want) {
			t.Fatal(want, body)
		}
	}
	if strings.Contains(body, "private-node") || strings.Count(body, `"id":"chat"`) != 3 {
		t.Fatal(body)
	}
	if strings.Contains(list("llm.model"), "chat") {
		t.Fatal("backend produced model")
	}
	model, err := api.namespaced(enterpriseModels).Create(ctx, contractSample(t, "model"), metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	cond := func(kind, state, reason string) fields {
		return fields{"type": kind, "status": state, "reason": reason, "observedGeneration": model.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "message": "private-status"}
	}
	parent := func(name, state, reason string) fields {
		return fields{"parentRef": fields{"name": "agentgateway-proxy", "sectionName": name}, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{cond("Accepted", "True", "Accepted"), cond("ResolvedRefs", state, reason)}}
	}
	spec := model.Object["spec"].(fields)
	spec["parentRefs"] = append(spec["parentRefs"].([]any), fields{"name": "agentgateway-proxy", "sectionName": "tls"})
	model, err = api.namespaced(enterpriseModels).Update(ctx, model, metav1.UpdateOptions{})
	check(t, err)
	model.Object["status"] = fields{"parents": []any{parent("http", "True", "ResolvedRefs"), parent("tls", "False", "BackendNotFound")}}
	_, err = api.namespaced(enterpriseModels).UpdateStatus(ctx, model, metav1.UpdateOptions{})
	check(t, err)
	create(inventory["llm.model"], "AgentgatewayModel", fields{"spec": fields{"parentRefs": []any{fields{"name": "proxy"}}, "provider": "OpenAI", "match": fields{"model": "gpt-*"}}})
	body = list("llm.model")
	if strings.Contains(body, "private-status") || strings.Contains(body, "openai-secret") || !strings.Contains(body, "BackendNotFound") || !strings.Contains(body, "https://api.openai.com/v1") {
		t.Fatal(body)
	}
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"readers"}})
		if out, err := exec.CommandContext(ctx, "node", "destinations.cjs", bearerUI(t, api, token)).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
}

func TestModelRedaction(t *testing.T) {
	o := &object{}
	o.SetNamespace("red")
	o.SetName("model")
	v := modelDetails(o, fields{"baseURL": "https://user:private@example.org/?token=private", "parentRefs": []any{fields{"name": "private-route", "kind": "HTTPRoute"}, fields{"namespace": "other", "name": "private-gateway"}}}, nil, visibility{namespaces: []string{"red"}, gateways: true})
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "private") {
		t.Fatal(string(b))
	}
}
