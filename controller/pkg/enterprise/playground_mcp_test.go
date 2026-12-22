package enterprise

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const petAudience = "solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/agentgateway-system/petstore/"

func petstoreGateway(t *testing.T) *httptest.Server {
	var connectorCalls atomic.Int32
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc toolRPC
		if r.Method != "POST" || r.URL.RequestURI() != "/petstore-mcp" || r.Header.Get("X-Inference-Key") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" || r.Referer() != "" || r.Header.Get("Authorization") != "Bearer inference-only" || json.NewDecoder(r.Body).Decode(&rpc) != nil || !rpc.valid() {
			t.Error("unexpected MCP request or credentials")
			http.Error(w, "invalid request", 400)
			return
		}
		session := "fixture-session"
		if rpc.Method == "initialize" {
			session = ""
			w.Header().Set("Mcp-Session-Id", "fixture-session")
		}
		if r.Header.Get("Mcp-Session-Id") != session {
			t.Error("unexpected session")
			http.Error(w, "bad session", 400)
			return
		}
		grant := func(section string) string {
			return "https://untrusted.invalid/connectors?audience=" + url.QueryEscape(petAudience+section)
		}
		version := r.Header.Get("Mcp-Protocol-Version")
		var result string
		switch rpc.Method {
		case "initialize":
			var params fields
			if json.Unmarshal(rpc.Params, &params) == nil && params["protocolVersion"] == "2025-11-25" {
				if version != "" {
					t.Error("unexpected initialize version header")
				}
				respond(w, fields{"jsonrpc": "2.0", "id": rpc.ID, "result": fields{"protocolVersion": "2025-11-25", "capabilities": fields{"tools": fields{}}, "instructions": "Untrusted name requires authorization: " + grant("get-inventory") + "\nHidden requires authorization: " + grant("hidden")}})
				return
			}
			result = `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"petstore","version":"1"}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"get-inventory_get-inventory","description":"Returns pet inventories by status.","inputSchema":{"type":"object"}},{"name":"get-pet-by-id_get-pet-by-id","description":"Find pet by ID.","inputSchema":{"type":"object","properties":{"petId":{"type":"integer"}},"required":["petId"]}}]}`
		case "tools/call":
			if version == "2025-11-25" {
				switch connectorCalls.Add(1) {
				case 2:
					http.Error(w, "session not found", 404)
					return
				case 3:
					w.WriteHeader(500)
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32603,"message":"failed to send message","data":"private"}}`, *rpc.ID)
					return
				}
				respond(w, fields{"jsonrpc": "2.0", "id": rpc.ID, "result": fields{"isError": true, "content": []fields{{"type": "text", "text": "Authorize Petstore to continue: " + grant("get-pet-by-id")}}}})
				return
			}
			var params fields
			if json.Unmarshal(rpc.Params, &params) != nil || value(params, "name") != "get-inventory_get-inventory" {
				http.Error(w, "private diagnostics", 403)
				return
			}
			result = `{"content":[{"type":"text","text":"{\"approved\":138,\"placed\":85}"}],"structuredContent":{"approved":138,"placed":85}}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, *rpc.ID, result)
	}))
	t.Cleanup(gateway.Close)
	return gateway
}

func checkMcpAccess(t *testing.T, api, restricted API, token string, route, backend *object) {
	q := url.Values{"name": {route.GetName()}, "namespace": {route.GetNamespace()}, "path": {"/petstore-mcp"}, "uid": {string(route.GetUID())}, "revision": {route.GetResourceVersion()}, "backendUID": {string(backend.GetUID())}, "backendRevision": {backend.GetResourceVersion()}}
	probe := func(server API, body string, status int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/playground/mcp?"+q.Encode(), strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Requested-With", "agentgateway")
		req.Header.Set("X-Inference-Key", "inference-only")
		req.Header.Set("Cookie", "session=private")
		req.Header.Set("Mcp-Session-Id", "fixture-session")
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "private")
		return w
	}
	const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	require.Equal(t, "fixture-session", probe(api, init, 200).Header().Get("Mcp-Session-Id"))
	probe(api, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202)
	require.Contains(t, probe(api, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, 200).Body.String(), "get-inventory_get-inventory")
	probe(api, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"invalid"}}`, 403)
	probe(api, `{"jsonrpc":"2.0","id":4,"method":"resources/read"}`, 400)
	probe(api, `[`+init+`]`, 400)
	probe(restricted, init, 409)
	for _, key := range []string{"namespace", "backendUID", "backendRevision", "revision", "uid", "path"} {
		old := q.Get(key)
		q.Set(key, "other")
		probe(api, init, 409)
		q.Set(key, old)
	}
}

func TestSessionEnded(t *testing.T) {
	const revoked = `{"jsonrpc":"2.0","error":{"code":-32603,"message":"failed to send message"}}`
	require.True(t, sessionEnded(500, []byte(revoked)))
	require.False(t, sessionEnded(400, []byte(revoked)))
	require.False(t, sessionEnded(500, []byte(strings.Replace(revoked, "-32603", "-32042", 1))))
	require.False(t, sessionEnded(500, []byte(strings.Replace(revoked, "message", "diagnostic", 1))))
	require.False(t, sessionEnded(404, []byte("route unavailable")))
	require.True(t, sessionEnded(404, []byte("session not found")))
}
