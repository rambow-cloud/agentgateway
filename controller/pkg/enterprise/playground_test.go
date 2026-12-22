package enterprise

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPlaygroundStream(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	ctx := t.Context()
	client := contractCluster(t)
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{"agentgateway-system"}, "mgmt-cluster"
	api := API{Identity: id, Operator: Operator{Client: client, Namespace: id.namespaces[0]}}
	model := contractSample(t, "model")
	model.Object["spec"].(fields)["match"] = fields{"model": "team/fast"}
	_, err := api.namespaced(enterpriseModels).Create(ctx, model, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	routes := api.namespaced(inventory["traffic.route"])
	parent := fields{"name": "agentgateway-proxy", "namespace": api.Namespace}
	route, err := routes.Create(ctx, &object{Object: fields{"kind": "HTTPRoute", "apiVersion": "gateway.networking.k8s.io/v1", "metadata": fields{"name": "openai"}, "spec": fields{"parentRefs": []any{parent}, "rules": []any{fields{"matches": []any{fields{"path": fields{"type": "PathPrefix", "value": "/openai"}}}, "backendRefs": []any{fields{"name": "chat", "port": int64(8080)}}}}}}}, metav1.CreateOptions{})
	check(t, err)
	condition := func(key string) fields {
		return fields{"type": key, "status": "True", "reason": key, "message": "verified", "observedGeneration": route.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}
	}
	route.Object["status"] = fields{"parents": []any{fields{"parentRef": parent, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{condition("Accepted"), condition("ResolvedRefs")}}}}
	route, err = routes.UpdateStatus(ctx, route, metav1.UpdateOptions{})
	check(t, err)
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "POST")
		if r.Method == "OPTIONS" {
			return
		}
		var body struct {
			Model    string
			Stream   bool
			Messages []struct{ Content string }
		}
		want := "/openai/v1/chat/completions"
		if r.Header.Get("Origin") != "" {
			want = "/v1/chat/completions"
		}
		if r.Method != "POST" || r.URL.RequestURI() != want || r.Header.Get("X-Inference-Key") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer inference-only" || r.Referer() != "" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "team/fast" || !body.Stream || len(body.Messages) == 0 {
			t.Error("invalid inference destination, credentials or request")
			http.Error(w, "invalid request", 400)
			return
		}
		prompt := body.Messages[len(body.Messages)-1].Content
		if prompt == "missing" {
			http.Error(w, "private diagnostic", 404)
			return
		}
		if prompt == "deny" {
			http.Error(w, "private diagnostic", 403)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"First\"}}]}\n\n")
		w.(http.Flusher).Flush()
		if prompt == "cancel" {
			select {
			case <-r.Context().Done():
			case <-time.After(8 * time.Second):
				t.Error("request was not cancelled")
			}
			return
		}
		time.Sleep(time.Second)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" response\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
	}))
	defer gateway.Close()
	token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"readers"}})
	disabled := bearerUI(t, api, token)
	api.Playground = gateway.URL
	api.playgroundTransport = gateway.Client().Transport
	q := url.Values{"namespace": {api.Namespace}, "name": {"openai"}, "uid": {string(route.GetUID())}, "path": {"/openai/v1/chat/completions"}, "revision": {route.GetResourceVersion()}}
	probe := func(expected int) {
		req := httptest.NewRequest("POST", "/api/playground/connect?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("expected %d, got %d: %s", expected, w.Code, w.Body)
		}
	}
	probe(204)
	for key, bad := range map[string]string{"namespace": "team-a", "uid": "other", "revision": "stale", "name": "unavailable", "path": "/other/v1/chat/completions"} {
		original := q.Get(key)
		q.Set(key, bad)
		probe(409)
		q.Set(key, original)
	}
	id.fine = true
	probe(409)
	id.fine = false
	// An accepted route is relevant even when RBAC hides it from the viewer.
	id.namespaces = append(id.namespaces, "team-a")
	// Keep a same-name, disjoint route in the second namespace for the browser.
	for _, path := range []string{"/openai", "/openai/v1/chat/completions", "/other/v1/chat/completions"} {
		other := route.DeepCopy()
		other.SetNamespace("team-a")
		if path != "/other/v1/chat/completions" {
			other.SetName("restricted")
		}
		other.SetUID("")
		other.SetResourceVersion("")
		other.SetManagedFields(nil)
		match := objects(objects(other.Object["spec"].(fields), "rules")[0], "matches")[0]
		if path != "/openai" {
			match["path"] = fields{"type": "Exact", "value": path}
		}
		otherRoutes := client.Resource(inventory["traffic.route"]).Namespace("team-a")
		other, err = otherRoutes.Create(ctx, other, metav1.CreateOptions{})
		check(t, err)
		other.Object["status"] = route.Object["status"]
		_, err = otherRoutes.UpdateStatus(ctx, other, metav1.UpdateOptions{})
		check(t, err)
		if other.GetName() == route.GetName() {
			probe(204)
			continue
		}
		probe(409)
		local := api
		id.fine = true
		w := httptest.NewRecorder()
		local.listConfig(ctx, w, "traffic.route", api.Namespace, func(kind, verb, key string) bool { return verb == "list" || key == api.Namespace+"/openai" })
		if w.Code != 200 || strings.Contains(w.Body.String(), "restricted") || strings.Contains(w.Body.String(), "/v1/chat/completions") || !strings.Contains(w.Body.String(), "openai") {
			t.Fatal(w.Body)
		}
		id.fine = false
		check(t, otherRoutes.Delete(ctx, other.GetName(), metav1.DeleteOptions{}))
		probe(204)
	}
	if os.Getenv("AGW_TEST_CLICKHOUSE") == "1" {
		api.Usage = traceStore(t, "JSON").Usage
	}
	if out, err := exec.CommandContext(ctx, "node", "playground.cjs", bearerUI(t, api, token), gateway.URL, disabled).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestPlaygroundPath(t *testing.T) {
	for _, path := range []string{"//another.host", "/openai/../other", "/a%2fb", "/a?b", "/a#b", "https://elsewhere", "/a//b", "/v1/./"} {
		if chatPath(fields{"path": fields{"value": path}}) != "" {
			t.Error(path)
		}
	}
	for _, m := range []fields{{"headers": []any{fields{"name": "secret"}}}, {"queryParams": []any{fields{"name": "key"}}}, {"method": "GET"}, {"path": fields{"type": "RegularExpression"}}, {"path": fields{"type": "Exact", "value": "/foo"}}} {
		if chatPath(m) != "" {
			t.Error(m)
		}
	}
	for _, path := range []string{"/openai/", "/openai/v1", "/openai/v1/chat", "/openai/v1/chat/completions"} {
		if chatPath(fields{"path": fields{"value": path}}) != "/openai/v1/chat/completions" {
			t.Error(path)
		}
	}
}
