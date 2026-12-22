package enterprise

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/agentgateway/agentgateway/api"
)

// The proxy makes the routing decision. The upstream records only the
// rewritten model and returns a deterministic 110 tokens per successful call.
func TestAutoBudgetProxy(t *testing.T) {
	if os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires a live proxy and disposable PostgreSQL")
	}
	t.Setenv("BUDGET_BACKEND", "postgres")
	t.Run("auto", func(t *testing.T) { checkDegrade(t, true, "premium", "standard") })
	t.Run("direct", func(t *testing.T) { checkDegrade(t, false, "gpt-4o-mini", "gpt-4o-mini") })
}

func checkDegrade(t *testing.T, auto bool, first, second string) {
	models := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Model string }
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "invalid body", 400)
			return
		}
		select {
		case models <- in.Model:
		default:
			t.Error("unexpected inference")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-auto","object":"chat.completion","created":1,"model":"served","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":20,"total_tokens":110}}`)
	}))
	defer server.Close()
	auth := &api.Policy{}
	check(t, protojson.Unmarshal([]byte(`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[{"key":"test-virtual-key"}]}}}`), auth))
	budget := &api.BudgetEnforcement{}
	for _, name := range []string{"first", "second", "cap", "log"} {
		entry := &api.BudgetEnforcement_Entry{Name: t.Name() + "/" + name, Subject: map[string]string{"requestedModel": "gpt-4o-mini"}, LimitUnit: "Tokens", Amount: 100, WindowUnit: "Day", Alignment: "Fixed", OnExceeded: "Degrade"}
		switch name {
		case "cap":
			entry.OnExceeded = "Block"
			entry.Amount = 220
		case "log":
			entry.OnExceeded = "Audit"
		}
		budget.Entries = append(budget.Entries, entry)
	}
	policy := &api.Policy{Key: "budget-auto", Kind: &api.Policy_Traffic{Traffic: &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_BudgetEnforcement{BudgetEnforcement: budget}}}}
	runProxy(t, []*api.Policy{auth, policy}, nil, false, func(post func(string) int, _ *atomic.Int32, _, _ func([]*api.Policy)) {
		for _, expected := range []string{first, second} {
			require.Equal(t, http.StatusOK, post("test-virtual-key"))
			require.Len(t, models, 1)
			require.Equal(t, expected, <-models)
		}
		require.Equal(t, http.StatusTooManyRequests, post("test-virtual-key"))
		require.Empty(t, models)
		t.Logf("two Degrade rules + Audit + Block: %s 200, %s 200, 429 before upstream", first, second)
	}, func(resources map[string]string) {
		resources["backend"] = fmt.Sprintf(`{"backend":{"key":"red/model","name":{"name":"model","namespace":"red"},"ai":{"providerGroups":[{"providers":[{"name":"local","openai":{},"baseUrl":"%s/v1"}]}]}}}`, server.URL)
		if !auto {
			return
		}
		resources["route"] = strings.Replace(resources["route"], "red/model", "red/router", 1)
		resources["router"] = `{"backend":{"key":"red/router","name":{"name":"router","namespace":"red"},"modelRouter":{"routerKey":"red/router"}}}`
		var targets []string
		for _, name := range []string{"basic", "standard", "premium"} {
			resources[name] = fmt.Sprintf(`{"modelRoute":{"key":"red/%[1]s","listenerKey":"red/ingress.http","routerKey":"red/router","match":{"model":"%[1]s"},"concreteModel":{"modelVisibility":"INTERNAL","backend":{"backend":"red/model"}}}}`, name)
			targets = append(targets, fmt.Sprintf(`{"model":"%[1]s","route":"red/%[1]s"}`, name))
		}
		resources["auto"] = fmt.Sprintf(`{"modelRoute":{"key":"red/auto","listenerKey":"red/ingress.http","routerKey":"red/router","match":{"model":"gpt-4o-mini"},"virtualModel":{"auto":{"targets":[%s]}}}}`, strings.Join(targets, ","))
	})
}
