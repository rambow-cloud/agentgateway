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
	backend := create(inventory["llm.provider"], "AgentgatewayBackend", fields{"spec": fields{"ai": fields{"provider": fields{"openai": fields{"model": "chat"}}}}})
	generation := backend.GetGeneration()
	cond := func(kind, state, reason string) fields {
		return fields{"type": kind, "status": state, "reason": reason, "observedGeneration": generation, "lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "message": "private-status"}
	}
	backend.Object["status"] = fields{"conditions": []any{cond("Accepted", "True", "PartiallyValid")}}
	_, err := api.namespaced(inventory["llm.provider"]).UpdateStatus(ctx, backend, metav1.UpdateOptions{})
	check(t, err)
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
	parent := func(name, state, reason string) fields {
		return fields{"parentRef": fields{"name": "agentgateway-proxy", "sectionName": name}, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{cond("Accepted", "True", "Accepted"), cond("ResolvedRefs", state, reason)}}
	}
	spec := model.Object["spec"].(fields)
	spec["parentRefs"] = append(spec["parentRefs"].([]any), fields{"name": "agentgateway-proxy", "sectionName": "tls"})
	model, err = api.namespaced(enterpriseModels).Update(ctx, model, metav1.UpdateOptions{})
	check(t, err)
	generation = model.GetGeneration()
	model.Object["status"] = fields{"parents": []any{parent("http", "True", "ResolvedRefs"), parent("tls", "False", "BackendNotFound")}}
	_, err = api.namespaced(enterpriseModels).UpdateStatus(ctx, model, metav1.UpdateOptions{})
	check(t, err)
	create(inventory["llm.model"], "AgentgatewayModel", fields{"spec": fields{"parentRefs": []any{fields{"name": "proxy"}}, "provider": "OpenAI", "match": fields{"model": "gpt-*"}}})
	body = list("llm.model")
	if strings.Contains(body, "private-status") || strings.Contains(body, "openai-secret") || !strings.Contains(body, "BackendNotFound") || !strings.Contains(body, "https://api.openai.com/v1") {
		t.Fatal(body)
	}
	// Exercise the same name across kinds, missing endpoints, and a visible
	// cross-namespace reference refused by the Gateway controller.
	id.namespaces = append(id.namespaces, "team-a")
	_, err = api.namespaced(services).Create(ctx, &object{Object: fields{"kind": "Service", "apiVersion": "v1", "metadata": fields{"name": "empty"}, "spec": fields{"ports": []any{fields{"port": int64(80)}}}}}, metav1.CreateOptions{})
	check(t, err)
	gateway := create(inventory["traffic.gateway"], "Gateway", fields{"spec": fields{"gatewayClassName": "agentgateway", "listeners": []any{fields{"name": "http", "protocol": "HTTP", "port": int64(80)}}}})
	generation = gateway.GetGeneration()
	gateway.Object["status"] = fields{"conditions": []any{cond("Accepted", "True", "Accepted"), cond("Programmed", "True", "Programmed")}}
	_, err = api.namespaced(inventory["traffic.gateway"]).UpdateStatus(ctx, gateway, metav1.UpdateOptions{})
	check(t, err)
	for _, target := range [][3]string{{ns, "chat-route", "chat"}, {"team-a", "denied-route", "chat"}, {"team-a", "chat-route", "other"}} {
		space, name := target[0], target[1]
		state, reason := "True", "ResolvedRefs"
		if name == "denied-route" {
			state, reason = "False", "RefNotPermitted"
		}
		routes := client.Resource(inventory["traffic.route"]).Namespace(space)
		parentRef := fields{"name": "chat"}
		link := fields{"name": target[2], "namespace": ns, "port": int64(443)}
		rule := fields{"matches": []any{fields{"path": fields{"type": "PathPrefix", "value": "/chat"}}}, "backendRefs": []any{link}}
		route, err := routes.Create(ctx, &object{Object: fields{"kind": "HTTPRoute", "apiVersion": "gateway.networking.k8s.io/v1", "metadata": fields{"name": name}, "spec": fields{"parentRefs": []any{parentRef}, "rules": []any{rule}}}}, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		generation = route.GetGeneration()
		route.Object["status"] = fields{"parents": []any{fields{"parentRef": parentRef, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{cond("Accepted", "True", "Accepted"), cond("ResolvedRefs", state, reason)}}}}
		_, err = routes.UpdateStatus(ctx, route, metav1.UpdateOptions{})
		check(t, err)
	}
	if os.Getenv("AGW_TEST_CLICKHOUSE") == "1" {
		api.Usage = traceStore(t, "JSON").Usage
		_, err = api.Usage.ExecContext(ctx, `INSERT INTO otel_traces_json SELECT now64()-toIntervalSecond(intDiv(number*number,48)),?,leftPad(toString(number),16,'0'),'',(4+number%9)*1000000,
		'{"cluster_name":"mgmt-cluster","k8s.namespace.name":"agentgateway-system"}'::JSON,
		toJSONString(map('route','agentgateway-system/chat-route','agw.gateway',if(number=0,'team-a/chat','agentgateway-system/chat'),'http.request.method','POST','http.response.status_code',if(number=0,'503','200')))::JSON FROM numbers(100)`, traceFixture)
		check(t, err)
		_, err = api.Usage.ExecContext(ctx, `INSERT INTO otel_traces_json SELECT now64(),?,'bbbbbbbbbbbbbbbb','',27000000,
		'{"cluster_name":"mgmt-cluster","k8s.namespace.name":"team-a"}'::JSON,
		'{"route":"team-a/chat-route","http.request.method":"POST","http.response.status_code":"200"}'::JSON`, traceFixture)
		check(t, err)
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

func TestModelParentIdentity(t *testing.T) {
	o := &object{}
	o.SetNamespace("red")
	ref := fields{"name": "edge", "sectionName": "http"}
	entry := func(controller string) fields {
		return fields{"parentRef": ref, "controllerName": controller, "conditions": []any{fields{"type": "Accepted", "status": "True", "observedGeneration": int64(0)}}}
	}
	spec := fields{"parentRefs": []any{fields{"name": "edge"}, ref, fields{"name": "edge", "port": int64(80)}}}
	for _, controller := range []string{"example.org/other", "agentgateway.dev/agentgateway"} {
		v := modelDetails(o, spec, fields{"parents": []any{entry(controller)}}, visibility{namespaces: []string{"red"}, gateways: true})
		parents := v["parents"].([]fields)
		if len(parents) != 3 || parents[0]["conditions"] != nil || parents[2]["conditions"] != nil || (parents[1]["conditions"] != nil) != (controller == "agentgateway.dev/agentgateway") {
			t.Fatal(parents)
		}
	}
}

func TestDestinationReferences(t *testing.T) {
	for _, spec := range []fields{
		{"mcp": fields{"targets": []any{fields{"static": fields{"port": int64(9090), "backendRef": fields{"name": "tools"}}}}}},
		{"ai": fields{"provider": fields{"custom": fields{"backendRef": fields{"name": "tools", "port": int64(9090)}}}}},
	} {
		for _, visible := range []bool{false, true} {
			endpoints := destinationDetails(&object{}, spec, nil, visibility{backends: visible})["endpoints"].([]fields)
			if !visible && len(endpoints) != 0 || visible && (len(endpoints) != 1 || endpoints[0]["reference"] != "Service / tools" || endpoints[0]["port"] != int64(9090) || endpoints[0]["ready"] != nil) {
				t.Fatal(endpoints)
			}
		}
	}
}
