package enterprise

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/agentgateway/agentgateway/api"
)

// Block the provider between the first delta and usage until the test has
// inspected the live counter, or until the proxy closes the connection.
type streamProbe struct {
	resume   chan struct{}
	attempts atomic.Int32
}

func (p *streamProbe) respond(t *testing.T, w http.ResponseWriter, r *http.Request, mode string) {
	if mode == "retry" && p.attempts.Add(1) == 1 {
		http.Error(w, "retry without usage", 502)
		return
	}
	if mode == "error" {
		http.Error(w, "failed without usage", 503)
		return
	}
	var body struct {
		Options struct {
			Include bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Error(err)
		return
	}
	prompt := 8
	if mode == "delayed" {
		prompt = 53
	}
	usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":2,"total_tokens":%d}`, prompt, prompt+2)
	if mode == "plain" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":%s}`, usage)
		return
	}
	if !body.Options.Include {
		t.Error("missing stream_options.include_usage")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	const base = `data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini",`
	fmt.Fprint(w, base+`"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`+"\n\n")
	w.(http.Flusher).Flush()
	if mode == "delayed" || mode == "cancel-before" {
		select {
		case <-p.resume:
			if mode == "cancel-before" {
				return
			}
		case <-r.Context().Done():
			return
		case <-time.After(8 * time.Second):
			if mode == "delayed" {
				t.Error("stream not resumed")
			}
			return
		}
	}
	if mode == "missing" {
		return
	}
	frame := base + `"choices":[],"usage":` + usage + "}\n\n"
	io.WriteString(w, frame)
	if mode == "duplicate" {
		io.WriteString(w, frame)
	}
	if mode == "cancel-after" {
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(8 * time.Second):
		}
		return
	}
	io.WriteString(w, "data: [DONE]\n\n")
}

func (p *streamProbe) verify(t *testing.T, ctx context.Context, addr string, status func(string) []fields, charges <-chan string) {
	balance := func() string {
		for _, row := range status("") {
			if value(row, "name") == "team-b/stream/tokens" {
				return value(row, "usage", "used")
			}
		}
		return ""
	}
	last := "0"
	for _, tc := range []struct {
		mode, used, amount string
		code               int
	}{
		{"error", "0", "", 503}, {"missing", "0", "", 200}, {"cancel-before", "0", "", 200},
		{"plain", "10", "10", 200}, {"duplicate", "20", "10", 200}, {"cancel-after", "30", "10", 200},
		{"retry", "40", "10", 200}, {"delayed", "95", "55", 200}, {"complete", "105", "10", 200}, {"blocked", "105", "", 429},
	} {
		body := fmt.Sprintf(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"test"}],"stream":%t}`, tc.mode != "plain")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(body))
		check(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-virtual-key")
		req.Header.Set("X-Stream-Probe", tc.mode)
		res, err := http.DefaultClient.Do(req)
		check(t, err)
		require.Equal(t, tc.code, res.StatusCode, tc.mode)
		scanner := bufio.NewScanner(res.Body)
		seen := false
		for scanner.Scan() {
			if tc.mode == "delayed" && !seen {
				require.Equal(t, last, balance())
				close(p.resume)
				seen = true
			}
			if tc.mode == "cancel-before" || tc.mode == "cancel-after" && strings.Contains(scanner.Text(), "total_tokens") {
				seen = true
				break
			}
		}
		check(t, scanner.Err())
		check(t, res.Body.Close())
		if tc.mode == "retry" {
			require.Equal(t, int32(2), p.attempts.Load())
		}
		if strings.HasPrefix(tc.mode, "cancel-") || tc.mode == "delayed" {
			require.True(t, seen, tc.mode)
		}
		if tc.amount != "" {
			select {
			case raw := <-charges:
				var events []fields
				check(t, json.Unmarshal([]byte(raw), &events))
				require.Len(t, events, 2, tc.mode)
				usd := "0.0000024"
				if tc.mode == "delayed" {
					usd = "0.00000915"
				}
				amounts := []string{value(events[0], "amount"), value(events[1], "amount")}
				require.ElementsMatch(t, []string{tc.amount, usd}, amounts, tc.mode)
			case <-time.After(5 * time.Second):
				t.Fatalf("%s missing settlement; balance %s", tc.mode, balance())
			}
		}
		require.Equal(t, tc.used, balance(), tc.mode)
		last = tc.used
		t.Logf("%s HTTP %d used=%s", tc.mode, tc.code, last)
	}
}

func streamBudget(original *api.Policy) *api.Policy {
	policy := proto.Clone(original).(*api.Policy)
	spec := policy.GetTraffic().GetBudgetEnforcement()
	tokens := spec.Entries[0]
	tokens.Name = "team-b/stream/tokens"
	usd := proto.Clone(tokens).(*api.BudgetEnforcement_Entry)
	usd.Name = "team-b/stream/cost"
	usd.LimitUnit = "USD"
	spec.Entries = append(spec.Entries, usd)
	return policy
}
