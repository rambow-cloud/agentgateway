package enterprise

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestScopeFailures(t *testing.T) {
	issuer, id := testIdentity(t)
	id.fine, id.cluster, id.namespaces = true, "mgmt-cluster", nil
	for i := range 36 {
		id.namespaces = append(id.namespaces, fmt.Sprintf("team-%02d", i))
	}
	policy := samplePolicy(t, "admins")
	policy.SetNamespace("team-00")
	policy.SetGeneration(1)
	policy.Object["status"] = fields{"observedGeneration": 1, "conditions": []any{fields{"type": "Accepted", "status": "True", "observedGeneration": 1}}}
	var failed atomic.Value
	failed.Store("")
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		parts := strings.Split(r.URL.Path, "/")
		ns, kind := parts[len(parts)-2], parts[len(parts)-1]
		if ns == failed.Load() || failed.Load() == "all" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if kind == managementPolicies.Resource {
			var items []any
			if ns == "team-00" {
				items = append(items, policy)
			}
			respond(w, fields{"kind": "EnterpriseAgentgatewayRBACPolicyList", "apiVersion": "enterpriseagentgateway.solo.io/v1alpha1", "items": items})
			return
		}
		respond(w, fields{"kind": "HTTPRouteList", "apiVersion": "gateway.networking.k8s.io/v1", "items": []any{fields{"kind": "HTTPRoute", "apiVersion": "gateway.networking.k8s.io/v1", "metadata": fields{"namespace": ns, "name": "orders", "uid": ns}}}})
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: 50, Burst: 100})
	check(t, err)
	api := API{Identity: id, Operator: Operator{Client: client, Namespace: "team-00"}}
	token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"platform-admins"}})
	get := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status %d, body %s", w.Code, w.Body)
		}
		return w
	}
	get("/api/runtime", 200)
	if reads.Load() != 0 {
		t.Fatal("runtime enumerated policies")
	}
	const path = "/api/config/resources/traffic.route"
	for _, tc := range []struct {
		ns   string
		rows int
	}{{"", 36}, {"team-35", 35}, {"team-00", 0}, {"", 36}} {
		failed.Store(tc.ns)
		start := time.Now()
		resp := get(path, 200)
		var data struct {
			Resources []fields
			Partial   bool
		}
		check(t, json.Unmarshal(resp.Body.Bytes(), &data))
		if data.Partial != (tc.ns != "") || len(data.Resources) != tc.rows || time.Since(start) >= 12*time.Second {
			t.Fatalf("namespace %q returned %d rows, partial=%t", tc.ns, len(data.Resources), data.Partial)
		}
	}
	failed.Store("all")
	get(path, 503)
	if os.Getenv("AGW_TEST_BROWSER") == "1" {
		failed.Store("team-35")
		if out, err := exec.CommandContext(t.Context(), "node", "route-access.cjs", bearerUI(t, api, token), "partial").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}
