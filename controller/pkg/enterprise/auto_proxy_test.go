package enterprise

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

func modelUpstream(t *testing.T, fail string) (string, <-chan string) {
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
		if in.Model == fail {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"error":{"message":"offline","type":"server_error"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl-auto","object":"chat.completion","created":1,"model":"served","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":20,"total_tokens":110}}`)
	}))
	t.Cleanup(server.Close)
	return server.URL, models
}

func checkDegrade(t *testing.T, auto bool, first, second string) {
	url, models := modelUpstream(t, "")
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
	runProxy(t, []*api.Policy{auth, policy}, nil, false, func(p proxyProbe) {
		for _, expected := range []string{first, second} {
			require.Equal(t, http.StatusOK, p.post("test-virtual-key"))
			require.Len(t, models, 1)
			require.Equal(t, expected, <-models)
		}
		require.Equal(t, http.StatusTooManyRequests, p.post("test-virtual-key"))
		require.Empty(t, models)
		t.Logf("two Degrade rules + Audit + Block: %s 200, %s 200, 429 before upstream", first, second)
	}, func(resources map[string]string) {
		resources["backend"] = fmt.Sprintf(`{"backend":{"key":"red/model","name":{"name":"model","namespace":"red"},"ai":{"providerGroups":[{"providers":[{"name":"local","openai":{},"baseUrl":"%s/v1"}]}]}}}`, url)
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

// The first attempt and the replay have the same client model but different
// provider overrides. Only the successful attempt may settle its usage.
func TestRetryModelBudgetProxy(t *testing.T) {
	if os.Getenv("AGENTGATEWAY_BIN") == "" {
		t.Skip("requires a live proxy and disposable PostgreSQL")
	}
	t.Setenv("BUDGET_BACKEND", "postgres")
	url, models := modelUpstream(t, "primary")
	var policies []*api.Policy
	for _, raw := range []string{
		`{"key":"auth","traffic":{"apiKeyAuth":{"mode":"STRICT","apiKeys":[{"key":"test-virtual-key"}]}}}`,
		`{"key":"retry","traffic":{"retry":{"retryStatusCodes":[503],"attempts":1,"backoff":"0.3s"}}}`,
		`{"key":"budget-retry","traffic":{"budgetEnforcement":{"entries":[
 {"name":"retry/limits/failed","subject":{"requestedModel":"gpt-4o-mini","model":"primary","provider":"openai"},"limitUnit":"Tokens","amount":100,"windowUnit":"Day","alignment":"Fixed","onExceeded":"Block"},
 {"name":"retry/limits/final","subject":{"requestedModel":"gpt-4o-mini","model":"backup","provider":"secondary"},"limitUnit":"Tokens","amount":100,"windowUnit":"Day","alignment":"Fixed","onExceeded":"Block"}
 ]}}}`,
	} {
		p := &api.Policy{}
		check(t, protojson.Unmarshal([]byte(raw), p))
		policies = append(policies, p)
	}
	runProxy(t, policies, nil, false, func(p proxyProbe) {
		require.Equal(t, 200, p.post("test-virtual-key"))
		require.Len(t, models, 2)
		require.Equal(t, "primary", <-models)
		require.Equal(t, "backup", <-models)
		usage := func() map[string]string {
			used := map[string]string{}
			for _, row := range p.status("") {
				used[value(row, "name")] = value(row, "usage", "used")
			}
			return used
		}
		want := map[string]string{"retry/limits/failed": "0", "retry/limits/final": "110"}
		require.Equal(t, want, usage())
		success := p.lastLog()
		require.Equal(t, "gpt-4o-mini", success["agw.ai.original_model"])
		require.Equal(t, "backup", success["gen_ai.request.model"])
		require.Equal(t, "secondary", success["gen_ai.provider.name"])
		require.Equal(t, "served", success["gen_ai.response.model"])
		var charges []fields
		check(t, json.Unmarshal([]byte(success["agw.ai.budgets.charges"]), &charges))
		require.Len(t, charges, 1)
		require.Equal(t, "110", value(charges[0], "amount"))
		require.NotEmpty(t, value(charges[0], "event"))
		require.Equal(t, 401, p.post("unknown"))
		failed := p.lastLog()
		delete(failed, "agw.dimensions.revision")
		require.Equal(t, map[string]string{"probe.id": failed["probe.id"]}, failed)
		require.Equal(t, 429, p.post("test-virtual-key"))
		require.Equal(t, want, usage())
		require.Empty(t, models)
	}, func(resources map[string]string) {
		resources["backend"] = fmt.Sprintf(`{"backend":{"key":"red/model","name":{"name":"model","namespace":"red"},"ai":{"providerGroups":[
 {"providers":[{"name":"primary","openai":{"model":"primary"},"baseUrl":"%[1]s/v1","inlinePolicies":[{"health":{"eviction":{"duration":"60s"}}}]}]},
 {"providers":[{"name":"backup","custom":{"model":"backup","providerOverride":"secondary","formats":[{"format":"COMPLETIONS","path":"/chat/completions"}]},"baseUrl":"%[1]s/v1"}]}
 ]}}}`, url)
	})
}
