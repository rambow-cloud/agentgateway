package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/stretchr/testify/require"
	logspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"istio.io/istio/pilot/pkg/util/protoconv"

	"github.com/agentgateway/agentgateway/api"
)

const resourceType = "type.googleapis.com/agentgateway.dev.resource.Resource"

type testADS struct {
	discovery.UnimplementedAggregatedDiscoveryServiceServer
	updates chan []*discovery.Resource
	errors  chan error
	acks    chan string
}

func (s *testADS) DeltaAggregatedResources(stream discovery.AggregatedDiscoveryService_DeltaAggregatedResourcesServer) error {
	inputs := make(chan *discovery.DeltaDiscoveryRequest)
	go func() {
		defer close(inputs)
		for {
			r, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case inputs <- r:
			case <-stream.Context().Done():
				return
			}
		}
	}()
	var send <-chan []*discovery.Resource
	n := 0
	for {
		select {
		case r, ok := <-inputs:
			if !ok {
				return nil
			}
			if r.ErrorDetail != nil {
				select {
				case s.errors <- fmt.Errorf("xDS NACK: %s", r.ErrorDetail.Message):
				default:
				}
			}
			if r.ResponseNonce != "" {
				if r.TypeUrl == resourceType && r.ErrorDetail == nil {
					select {
					case s.acks <- r.ResponseNonce:
					case <-stream.Context().Done():
						return nil
					}
				}
				continue
			}
			if r.TypeUrl == resourceType {
				send = s.updates
				continue
			}
			if err := stream.Send(&discovery.DeltaDiscoveryResponse{Nonce: "empty", TypeUrl: r.TypeUrl}); err != nil {
				return err
			}
		case resources := <-send:
			n++
			if err := stream.Send(&discovery.DeltaDiscoveryResponse{Resources: resources, TypeUrl: resourceType, Nonce: fmt.Sprint(n), SystemVersionInfo: fmt.Sprint(n)}); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

// Feed translated policies to the actual Rust data plane over Delta ADS.
// The listener and local provider are test fixtures. No external AI service is used.
func exerciseProxy(t *testing.T, before, after []*api.Policy, checkBudget bool) {
	runProxy(t, before, after, checkBudget, nil)
}

type proxyProbe struct {
	addr            string
	update          func(string, *api.Resource)
	post            func(string) int
	calls           *atomic.Int32
	install, reject func([]*api.Policy)
	status          func(string) []fields
	lastLog         func() map[string]string
}

func runProxy(t *testing.T, before, after []*api.Policy, checkBudget bool, verify func(proxyProbe), configure ...func(map[string]string)) {
	binary := os.Getenv("AGENTGATEWAY_BIN")
	if binary == "" {
		t.Log("set AGENTGATEWAY_BIN and AGW_TEST_TENANT_DATABASE_URL for the live proxy check")
		return
	}
	db := os.Getenv("AGW_TEST_TENANT_DATABASE_URL")
	if db == "" {
		t.Fatal("use an empty disposable PostgreSQL database")
	}
	streams := streamProbe{resume: make(chan struct{})}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode := r.Header.Get("X-Stream-Probe"); mode != "" {
			streams.respond(t, w, r, mode)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodGet && r.URL.Path == "/probe" {
			_, _ = io.WriteString(w, "origin ready")
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":20,"total_tokens":110}}`)
	}))
	defer server.Close()
	ads := &testADS{updates: make(chan []*discovery.Resource, 2), errors: make(chan error, 4), acks: make(chan string, 4)}
	service := grpc.NewServer()
	discovery.RegisterAggregatedDiscoveryServiceServer(service, ads)
	xds, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	go func() { _ = service.Serve(xds) }()
	defer service.Stop()
	binding, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	addr := binding.Addr().String()
	port := binding.Addr().(*net.TCPAddr).Port
	admin, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	adminAddr := admin.Addr().String()
	check(t, admin.Close())
	check(t, binding.Close())
	encode := func(name, version string, r *api.Resource) *discovery.Resource {
		return &discovery.Resource{Name: name, Version: version, Resource: protoconv.MessageToAny(r)}
	}
	var resources []*discovery.Resource
	definitions := map[string]string{
		"bind":     fmt.Sprintf(`{"bind":{"key":"http","port":%d,"protocol":"HTTP"}}`, port),
		"listener": `{"listener":{"key":"red/ingress.http","bindKey":"http","name":{"gatewayName":"ingress","gatewayNamespace":"red","listenerName":"http"},"protocol":"HTTP"}}`,
		"route":    `{"route":{"key":"red/chat.00.http","listenerKey":"red/ingress.http","name":{"kind":"HTTPRoute","namespace":"red","name":"chat"},"matches":[{"path":{"pathPrefix":"/"}}],"backends":[{"backend":{"backend":"red/model"},"weight":1}]}}`,
		"probe":    fmt.Sprintf(`{"route":{"key":"red/probe.00.http","listenerKey":"red/ingress.http","name":{"kind":"HTTPRoute","namespace":"red","name":"probe"},"matches":[{"path":{"exact":"/probe"}}],"backends":[{"backend":{"inline":{"hostname":"127.0.0.1","port":%d}},"weight":1}]}}`, server.Listener.Addr().(*net.TCPAddr).Port),
		"backend":  fmt.Sprintf(`{"backend":{"key":"red/model","name":{"name":"model","namespace":"red"},"ai":{"providerGroups":[{"providers":[{"name":"local","openai":{},"baseUrl":"%s/v1"}]}]}}}`, server.URL),
	}
	for _, setup := range configure {
		setup(definitions)
	}
	for name, js := range definitions {
		r := &api.Resource{}
		check(t, protojson.Unmarshal([]byte(js), r))
		resources = append(resources, encode(name, "1", r))
	}
	records := make(chan map[string]string, 32)
	charges := make(chan string, 16)
	misses := make(chan string, 16)
	// Legacy virtual keys also check 429, but only native policies emit
	// entry telemetry and expose a Kubernetes budget status.
	var native, missing *api.Policy
	for _, p := range before {
		if p.GetTraffic().GetBudgetEnforcement() != nil {
			native = p
		}
	}
	if native != nil {
		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			var logs logspb.ExportLogsServiceRequest
			if err != nil || proto.Unmarshal(data, &logs) != nil {
				t.Errorf("invalid OTLP logs")
				w.WriteHeader(400)
				return
			}
			if bytes.Contains(data, []byte("test-virtual-key")) {
				t.Error("credential present in OTLP")
			}
			for _, resource := range logs.ResourceLogs {
				for _, scope := range resource.ScopeLogs {
					for _, record := range scope.LogRecords {
						log := map[string]string{}
						for _, attr := range record.Attributes {
							var destination chan string
							switch attr.Key {
							case "agw.dimensions.revision", "agw.metering.event_id", "agw.metering.scope", "agentgateway.legacyBudgetUser",
								"probe.id", "gen_ai.request.model", "gen_ai.provider.name", "agw.ai.original_model", "gen_ai.response.model":
								log[attr.Key] = attr.Value.GetStringValue()
								continue
							case "agw.ai.budgets.no_match_action":
								destination = misses
							case "agw.ai.budgets.charges":
								log[attr.Key] = attr.Value.GetStringValue()
								destination = charges
							default:
								continue
							}
							select {
							case destination <- attr.Value.GetStringValue():
							default:
								t.Errorf("unexpected extra %s", attr.Key)
							}
						}
						if verify != nil && log["probe.id"] != "" {
							select {
							case records <- log:
							default:
								t.Error("unexpected extra access logs")
							}
						}
					}
				}
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			w.WriteHeader(200)
		}))
		defer sink.Close()
		// Try to overwrite trusted audit fields with a client-controlled value.
		cfg := fmt.Sprintf(`{"policy":{"key":"budget-logs","target":{"gateway":{"name":"ingress","namespace":"red"}},"frontend":{"logging":{"otlpAccessLog":{"fields":{"add":[{"name":"probe.id","expression":"request.headers['x-probe-id']"},
{"name":"agw.dimensions.revision","expression":"request.headers['x-probe-id']"},{"name":"agw.metering.event_id","expression":"request.headers['x-probe-id']"},{"name":"agw.metering.scope","expression":"request.headers['x-probe-id']"}
]},"providerBackend":{"inline":{"hostname":"127.0.0.1","port":%d}},"export":{"batch":{"maxRecords":1}}}}}}}`, sink.Listener.Addr().(*net.TCPAddr).Port)
		logPolicy := &api.Resource{}
		check(t, protojson.Unmarshal([]byte(cfg), logPolicy))
		resources = append(resources, encode("budget-logs", "1", logPolicy))
	}
	policies := func(list []*api.Policy, version string) []*discovery.Resource {
		var result []*discovery.Resource
		for _, original := range list {
			p := proto.Clone(original).(*api.Policy)
			p.Target = &api.PolicyTarget{Kind: &api.PolicyTarget_Route{Route: &api.PolicyTarget_RouteTarget{Kind: "HTTPRoute", Namespace: "red", Name: "chat"}}}
			result = append(result, encode(p.Key, version, &api.Resource{Kind: &api.Resource_Policy{Policy: p}}))
		}
		return result
	}
	ads.updates <- append(resources, policies(before, "1")...)
	dir := t.TempDir()
	file := filepath.Join(dir, "gateway.yaml")
	check(t, os.WriteFile(file, []byte(fmt.Sprintf(`config:
  standardAttributes:
    legacyBudgetUser: apiKey.agwNative.user
  database:
    url: "${DATABASE_URL}"
  logging:
    database:
      enabled: false
  metering:
    outbox: %s/outbox
    gateway: ingress
    priceVersion: v1
`, dir)), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-f", file)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+db, "NAMESPACE=red", "GATEWAY=ingress", "XDS_ADDRESS=http://"+xds.Addr().String(), "ADMIN_ADDR="+adminAddr, "STATS_ADDR=127.0.0.1:0", "READINESS_ADDR=127.0.0.1:0", "UI_READ_ONLY=true", "ADMIN_UI_ENABLED=false")
	var log bytes.Buffer
	cmd.Stderr = &log
	cmd.Stdout = &log
	check(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
		if t.Failed() {
			s := strings.ReplaceAll(log.String(), db, "[redacted]")
			t.Log(s[:min(len(s), 3000)] + s[max(0, len(s)-960):])
		}
	}()
	seq := 0
	send := func(token string) (int, []byte) {
		select {
		case err := <-ads.errors:
			t.Fatal(err)
		default:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"test"}]}`))
		check(t, err)
		req.Header.Set("Content-Type", "application/json")
		seq++
		req.Header.Set("X-Probe-ID", fmt.Sprint(seq))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		result, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer result.Body.Close()
		body, err := io.ReadAll(result.Body)
		check(t, err)
		return result.StatusCode, body
	}
	post := func(token string) int {
		code, _ := send(token)
		return code
	}
	acked := func(version string) {
		t.Helper()
		select {
		case got := <-ads.acks:
			if got != version {
				t.Fatalf("xDS ACK %s, expected %s", got, version)
			}
		case err := <-ads.errors:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatalf("missing ACK for %s", version)
		}
	}
	probe := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/probe", nil)
		check(t, err)
		resp, err := http.DefaultClient.Do(req)
		check(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		check(t, err)
		if resp.StatusCode != http.StatusOK || string(body) != "origin ready" {
			t.Fatalf("probe: HTTP %d %s", resp.StatusCode, body)
		}
	}
	budgetStatus := func(query string) []fields {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+adminAddr+"/api/budgets/status"+query, nil)
		check(t, err)
		resp, err := http.DefaultClient.Do(req)
		check(t, err)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("budget status HTTP %d", resp.StatusCode)
		}
		var data struct{ Budgets []fields }
		check(t, json.NewDecoder(resp.Body).Decode(&data))
		return data.Budgets
	}
	acked("1")
	eventually(t, func() bool { return post("unknown") == 401 })
	version := 1
	install := func(list []*api.Policy) {
		version++
		ads.updates <- policies(list, fmt.Sprint(version))
		acked(fmt.Sprint(version))
	}
	if verify != nil {
		reject := func(list []*api.Policy) {
			t.Helper()
			version++
			ads.updates <- policies(list, fmt.Sprint(version))
			select {
			case err := <-ads.errors:
				require.ErrorContains(t, err, "budget backend mismatch")
			case <-ads.acks:
				t.Fatal("proxy accepted a different budget backend")
			case <-ctx.Done():
				t.Fatal("missing backend mismatch NACK")
			}
		}
		lastLog := func() map[string]string {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case record := <-records:
					if record["probe.id"] == fmt.Sprint(seq) {
						return record
					}
				case <-deadline:
					t.Fatalf("no access log for probe %d", seq)
				}
			}
		}
		update := func(name string, resource *api.Resource) {
			t.Helper()
			version++
			ads.updates <- []*discovery.Resource{encode(name, fmt.Sprint(version), resource)}
			acked(fmt.Sprint(version))
		}
		verify(proxyProbe{addr, update, post, &calls, install, reject, budgetStatus, lastLog})
		return
	}

	probe()
	// Simulate a more specific authentication policy returning an ordinary
	// credential with the same role. It must fail the enterprise Require rule.
	var conflicting []*api.Policy
	for _, p := range before {
		other := proto.Clone(p).(*api.Policy)
		if auth := other.GetTraffic().GetApiKeyAuth(); auth != nil {
			missing = other
			auth.ApiKeys[0].Metadata, err = structpb.NewStruct(map[string]any{"role": "developer"})
			check(t, err)
		}
		conflicting = append(conflicting, other)
	}
	install(conflicting)
	if code := post("test-virtual-key"); code != 403 {
		t.Fatalf("substituted credential got HTTP %d", code)
	}
	install(before)
	if code := post("test-virtual-key"); code != 200 {
		t.Fatalf("valid key: HTTP %d", code)
	}
	if checkBudget {
		time.Sleep(time.Second)
		if code := post("test-virtual-key"); code != 429 {
			t.Fatalf("budget: HTTP %d", code)
		}
	}
	if native != nil {
		rows := budgetStatus("")
		if len(rows) != 1 || value(rows[0], "name") != "team-b/team-budgets/team" || value(rows[0], "usage", "used") != "110" || value(rows[0], "usage", "remaining") != "0" {
			t.Fatalf("incorrect native usage: %v", rows)
		}
		window := rows[0]["window"].(fields)
		start, end := window["start"].(float64), window["end"].(float64)
		now := float64(time.Now().UnixMilli())
		if now < start || now >= end || end-start != window["durationMs"] || window["expired"] != false || rows[0]["usage"].(fields)["exceeded"] != true {
			t.Fatalf("incorrect budget window: %v", rows)
		}
		if len(budgetStatus("?apiKeyName=test-virtual-key")) != 0 {
			t.Fatal("native counters leaked into per-key lookup")
		}
		select {
		case raw := <-charges:
			var records []fields
			check(t, json.Unmarshal([]byte(raw), &records))
			if len(records) != 1 || records[0]["amount"] != "110" || records[0]["start"] != start || records[0]["end"] != end || records[0]["entry"] != "kubernetes:b370d08440296d98372c6608c015d04975710a4403a53f36cdbdf3943f4db08a" || records[0]["scope"] != records[0]["entry"] || value(records[0], "event") == "" || strings.Contains(raw, "platform") || strings.Contains(raw, "test-virtual-key") {
				t.Fatal("unexpected OTLP settlement")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing budget charge in OTLP access log")
		}
		t.Logf("observed 110/100 tokens on admin listener in [%v, %v)", start, end)
	}
	if native != nil {
		require.NotNil(t, missing)
		assertAdmission(t, native, missing, after, install, func() (int, []byte) { return send("test-virtual-key") }, &calls, misses)
		list := make([]*api.Policy, 0, len(before))
		for _, p := range before {
			if p == native {
				p = streamBudget(p)
			}
			list = append(list, p)
		}
		retry := &api.Policy{}
		check(t, protojson.Unmarshal([]byte(`{"key":"stream-retry","traffic":{"retry":{"retryStatusCodes":[502],"attempts":1}}}`), retry))
		install(append(list, retry))
		streams.verify(t, ctx, addr, budgetStatus, charges)
	}
	install(after)
	eventually(t, func() bool { code := post("test-virtual-key"); return code == 401 || code == 403 })
	if native != nil && len(budgetStatus("")) != 0 {
		t.Fatal("withdrawn budget still visible on admin listener")
	}
	t.Log("live proxy: HTTP 401, 403, 200, then denied after revocation")
	service.Stop()
	started := time.Now()
	for range 5 {
		time.Sleep(400 * time.Millisecond)
		probe()
		if code := post("test-virtual-key"); code != 401 && code != 403 {
			t.Fatalf("revocation during xDS outage: HTTP %d", code)
		}
	}
	if len(charges) > 0 {
		t.Fatal("extra OTLP charge after denial")
	}
	t.Logf("ADS stopped for %s: 5 origin probes succeeded, 5 revoked calls denied", time.Since(started))
}

// Use the same translated snapshots and authenticated request for all cases.
// Only the key metadata and admission settings change. The provider counts
// actual requests so a local 403 cannot hide accidental upstream traffic.
func assertAdmission(t *testing.T, budget, missing *api.Policy, empty []*api.Policy, install func([]*api.Policy), send func() (int, []byte), calls *atomic.Int32, misses <-chan string) {
	t.Helper()
	expectMiss := func(action string) {
		t.Helper()
		select {
		case got := <-misses:
			require.Equal(t, action, got)
		case <-time.After(5 * time.Second):
			t.Fatal("missing OTLP no-match action")
		}
	}
	attempt := func(list []*api.Policy, errorCode, action string) {
		t.Helper()
		install(list)
		count := calls.Load()
		status, body := send()
		if errorCode == "" {
			require.Equal(t, 200, status)
			require.Equal(t, count+1, calls.Load())
		} else {
			require.Equal(t, 403, status)
			var data fields
			check(t, json.Unmarshal(body, &data))
			require.Equal(t, errorCode, value(data, "error", "code"))
			require.Equal(t, "permission_error", value(data, "error", "type"))
			require.Equal(t, count, calls.Load())
		}
		if action != "" {
			expectMiss(action)
		}
		t.Logf("admission: HTTP %d code=%s no_match_action=%s", status, errorCode, action)
	}
	// First drain the no-match rejection of the earlier substituted credential.
	expectMiss("BLOCK")
	policy := proto.Clone(budget).(*api.Policy)
	spec := policy.GetTraffic().GetBudgetEnforcement()
	require.Len(t, spec.Entries, 1)
	team := spec.Entries[0]
	global := proto.Clone(team).(*api.BudgetEnforcement_Entry)
	global.Subject = nil
	global.Name = "team-b/team-budgets/global"
	spec.Entries = append(spec.Entries, global)
	team.BlockUnresolved = true
	changed := []*api.Policy{missing, policy}
	attempt(changed, "unresolved_budget_subject", "")
	team.Subject["model"] = "other"
	spec.Entries = spec.Entries[:1]
	attempt(changed, "no_matching_budget", "BLOCK")
	delete(team.Subject, "model")
	team.BlockUnresolved = false
	attempt(changed, "no_matching_budget", "BLOCK")
	spec.Entries = nil
	spec.BlockUnmatched = false
	attempt(changed, "", "ALLOW")
	attempt(empty, "no_matching_budget", "BLOCK")
}
