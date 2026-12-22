package enterprise

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTracePaths(t *testing.T) {
	defaults, err := traceMetadata("")
	require.NoError(t, err)
	require.Len(t, defaults, 207)
	extra, err := traceMetadata(`["gen_ai.request.user","custom","extra.tags"]`)
	require.NoError(t, err)
	for _, raw := range []string{`"url.query"`, `["gen_ai.*"]`, `[null]`, `[false]`} {
		_, err = traceMetadata(raw)
		require.Error(t, err)
	}
	attrs := fields{
		"url":              fields{"path": "/mcp", "query": "private"},
		"mcp":              fields{"method": fields{"name": "tools/call"}, "tool": fields{"arguments": "private", "result": "private"}, "resource": fields{"uri": "private"}, "error": fields{"message": "private"}},
		"gen_ai.tool.name": "echo", "gen_ai.request.user": "alice", "gen_ai.request.model": "chat",
		"custom": fields{"nested": "private"}, "extra.tags": []any{"ok"}, "prompt": "private",
	}
	safe := traceAttributes(attrs, defaults, false)
	require.Equal(t, "/mcp", safe["url.path"])
	require.Equal(t, "tools/call", safe["mcp.method.name"])
	require.Equal(t, "echo", safe["gen_ai.tool.name"])
	for _, key := range []string{"gen_ai.request", "mcp.tool", "mcp.resource", "mcp.error", "custom", "prompt", "url"} {
		require.Equal(t, redactedTrace, safe[key], key)
	}
	require.NotContains(t, safe, "mcp.tool.arguments")
	require.NotContains(t, safe, "mcp.tool.result")
	allowed := traceAttributes(attrs, extra, false)
	require.Equal(t, redactedTrace, allowed["custom"])
	require.Equal(t, "alice", allowed["gen_ai.request.user"])
	require.Equal(t, []any{"ok"}, allowed["extra.tags"])
	require.Equal(t, "private", traceAttributes(attrs, defaults, true)["mcp.tool.arguments"])
}

func TestNestedTraceObjects(t *testing.T) {
	metadata, err := traceMetadata("")
	require.NoError(t, err)
	for _, v := range []any{
		map[string]string{"arguments": "private"},
		[]any{fields{"arguments": "private"}},
		[]any{[]any{fields{"arguments": "private"}}},
		fields{"arguments": fields{"customer@example.org": fields{"value": "private"}}},
	} {
		require.Equal(t, fields{"mcp.tool": redactedTrace}, traceAttributes(fields{"mcp.tool": v}, metadata, false))
	}
	metadata["mcp.tool.arguments.id"] = true
	got := traceAttributes(fields{"mcp.tool.arguments.id": "allowed", "mcp.tool.result.private.name": "secret", "mcp.tool.arguments.customer_42.value": "private", "mcp.tool.arguments.account_99": "private"}, metadata, false)
	require.Equal(t, fields{"mcp.tool.arguments.id": "allowed", "mcp.tool": redactedTrace}, got)
}

func TestTracePolicy(t *testing.T) {
	a := API{Identity: &Identity{fine: true}, caller: subject{roles: []string{"global.Admin"}}}
	require.False(t, a.canReadTracePayloads())
	gs := grants{{Resource: budgets, Access: "manage"}}
	var err error
	a.routeGrants = func() (grants, error) { return gs, err }
	require.False(t, a.canReadTracePayloads())
	gs = append(gs, grant{Resource: tracePayloads, Access: "view"})
	require.True(t, a.canReadTracePayloads())
	err = errors.New("policy unavailable")
	require.False(t, a.canReadTracePayloads())
	a.Identity.fine = false
	require.True(t, a.canReadTracePayloads())
}
