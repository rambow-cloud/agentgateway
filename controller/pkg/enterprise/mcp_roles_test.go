package enterprise

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/agentgateway/agentgateway/api"
)

func checkMCPRoles(t *testing.T, auth *api.Policy, allow, revoked *api.TrafficRoleBindings) {
	impl := &mcp.Implementation{Name: "role-test", Version: "1"}
	server := mcp.NewServer(impl, nil)
	var calls atomic.Int32
	for _, name := range []string{"echo", "hidden", "other"} {
		mcp.AddTool(server, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			calls.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	}
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer upstream.Close()
	rule := func(grants *api.TrafficRoleBindings) *api.Resource {
		r := &api.Resource{}
		check(t, protojson.Unmarshal([]byte(`{"policy":{"key":"mcp-roles","target":{"backend":{"kind":"EnterpriseAgentgatewayBackend","namespace":"red","name":"tools"}},"backend":{"mcpAuthorization":{"allow":["mcp.tool.name in ['echo','hidden']"],"require":["ent.has_role('ai-user')"],"deny":["mcp.tool.name == 'hidden'"]}}}}`), r))
		r.GetPolicy().GetBackend().GetMcpAuthorization().RoleBindings = grants
		return r
	}
	runProxy(t, []*api.Policy{auth}, nil, false, func(p proxyProbe) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		client := mcp.NewClient(impl, nil)
		httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-virtual-key"}))
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: "http://" + p.addr + "/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
		check(t, err)
		defer session.Close()
		list := func() []*mcp.Tool {
			res, err := session.ListTools(ctx, nil)
			check(t, err)
			return res.Tools
		}
		call := func(name string, permitted bool) {
			t.Helper()
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: fields{}})
			if permitted {
				check(t, err)
				require.False(t, res.IsError)
				return
			}
			var rpc *jsonrpc.Error
			require.ErrorAs(t, err, &rpc)
			require.EqualValues(t, -32602, rpc.Code)
			require.Equal(t, "unknown resource", rpc.Message)
		}
		tools := list()
		require.Len(t, tools, 1)
		require.Equal(t, "echo", tools[0].Name)
		call("echo", true)
		call("hidden", false)
		call("other", false)
		require.Equal(t, int32(1), calls.Load())
		p.update("mcp-roles", rule(revoked))
		require.Empty(t, list())
		call("echo", false)
		require.Equal(t, int32(1), calls.Load())
		p.update("mcp-roles", rule(allow))
		require.Len(t, list(), 1)
		call("echo", true)
		require.Equal(t, int32(2), calls.Load())
	}, func(resources map[string]string) {
		const key = "enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/red/tools"
		resources["route"] = strings.Replace(resources["route"], "red/model", key, 1)
		resources["backend"] = fmt.Sprintf(`{"backend":{"key":%q,"name":{"kind":"EnterpriseAgentgatewayBackend","namespace":"red","name":"tools"},"mcp":{"targets":[{"name":"local","path":"/mcp","protocol":"STREAMABLE_HTTP","backend":{"inline":{"hostname":"127.0.0.1","port":%d}}}]}}}`, key, upstream.Listener.Addr().(*net.TCPAddr).Port)
		raw, err := protojson.Marshal(rule(allow))
		check(t, err)
		resources["mcp-roles"] = string(raw)
	})
}
