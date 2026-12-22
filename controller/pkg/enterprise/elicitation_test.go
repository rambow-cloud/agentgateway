package enterprise

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

func TestElicitationChallenge(t *testing.T) {
	require.Nil(t, mcpErrorBody(strings.NewReader(strings.Repeat(" ", 4096)+`{"url":"https://host/elicitations"}`)))
	for _, bad := range []string{"", "[]", `{"url":"javascript:alert(1)"}`, `{"url":"https://other.test/authorize"}`, `{"url":"https://ui.test/elicitations?code=private"}`, `{"url":"https://user@host/elicitations"}`} {
		require.False(t, elicitationChallenge([]byte(bad)))
	}
	require.True(t, elicitationChallenge([]byte(`{"url":"https://ui.test/elicitations","status_url":null}`)))
}

func TestInteractiveElicitation(t *testing.T) {
	ctx := t.Context()
	client := contractCluster(t)
	const ns = "interactive-elicitation"
	_, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).Create(ctx, &object{Object: fields{"kind": "Namespace", "apiVersion": "v1", "metadata": fields{"name": ns}}}, metav1.CreateOptions{})
	check(t, err)
	data, err := os.ReadFile("../../../deploy/enterprise/interactive-elicitation.yaml")
	check(t, err)
	docs := strings.Split(strings.ReplaceAll(string(data), "${GITHUB_CLIENT_ID}", "test-client"), "\n---\n")
	require.Len(t, docs, 3)
	var objects []*object
	for i, gvr := range []schema.GroupVersionResource{enterpriseBackends, enterprisePolicies, inventory["traffic.route"]} {
		obj := &object{}
		check(t, yaml.Unmarshal([]byte(docs[i]), obj))
		created, err := client.Resource(gvr).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{FieldValidation: "Strict"})
		check(t, err)
		objects = append(objects, created)
	}
	backend, route := objects[0], objects[2]
	condition := func(name string) fields {
		return fields{"type": name, "status": "True", "reason": name, "message": "test", "observedGeneration": route.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}
	}
	route.Object["status"] = fields{"parents": []any{fields{"parentRef": fields{"name": "agentgateway-proxy", "namespace": systemNS}, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{condition("Accepted"), condition("ResolvedRefs")}}}}
	route, err = client.Resource(inventory["traffic.route"]).Namespace(ns).UpdateStatus(ctx, route, metav1.UpdateOptions{})
	check(t, err)
	var calls atomic.Int32
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := calls.Add(1)
		var msg toolRPC
		if r.URL.RequestURI() != "/mcp/github" || r.Header.Get("Authorization") != "Bearer user-one" || r.Header.Get("Cookie") != "" || json.NewDecoder(r.Body).Decode(&msg) != nil {
			t.Error("unexpected MCP request")
		}
		session, version := r.Header.Get("Mcp-Session-Id"), r.Header.Get("MCP-Protocol-Version")
		if msg.Method == "initialize" {
			if session != "" || version != "" {
				t.Error("reused an earlier session")
			}
			// The overview shows 500. The GitHub walkthrough returns 400.
			if attempt <= 2 {
				if attempt == 1 {
					w.WriteHeader(500)
				} else {
					w.WriteHeader(400)
				}
				_, _ = io.WriteString(w, `{"url":"http://localhost:8090/elicitations","status_url":null,"details":"private"}`)
				return
			}
			w.Header().Set("Mcp-Session-Id", "new-session")
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: "+`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}}}}`+"\n\n", *msg.ID)
			return
		}
		if session != "new-session" || version != "2025-03-26" {
			t.Error("missing negotiated protocol or session")
		}
		switch msg.Method {
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			respond(w, fields{"jsonrpc": "2.0", "id": msg.ID, "result": fields{"tools": []fields{{"name": "get_me", "inputSchema": fields{"type": "object"}}}}})
		case "tools/call":
			var params fields
			if json.Unmarshal(msg.Params, &params) != nil || params["name"] != "get_me" {
				t.Error("unexpected tool")
			}
			respond(w, fields{"jsonrpc": "2.0", "id": msg.ID, "result": fields{"structuredContent": fields{"login": "sample-user"}}})
		default:
			t.Error("unexpected request")
		}
	}))
	defer gateway.Close()
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{ns, systemNS}, "mgmt-cluster"
	api := API{Operator: Operator{Client: client, Namespace: systemNS}, Identity: id, Playground: gateway.URL, playgroundTransport: gateway.Client().Transport}
	token := issuer.sign(fields{"Groups": []string{"readers"}})
	q := url.Values{"namespace": {ns}, "name": {route.GetName()}, "path": {"/mcp/github"}, "uid": {string(route.GetUID())}, "revision": {route.GetResourceVersion()}, "backendUID": {string(backend.GetUID())}, "backendRevision": {backend.GetResourceVersion()}}
	req := httptest.NewRequest("POST", "/api/playground/mcp?"+q.Encode(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Inference-Key", "user-one")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	require.Equal(t, 400, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"elicitation_required"}`, w.Body.String())
	require.Equal(t, int32(1), calls.Load())
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		if out, err := exec.CommandContext(ctx, "node", "elicitation.cjs", bearerUI(t, api, token)).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		require.Equal(t, int32(6), calls.Load())
	}
}
