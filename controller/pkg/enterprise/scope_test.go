package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func TestScopeFailures(t *testing.T) {
	issuer, id := testIdentity(t)
	id.fine, id.cluster, id.namespaces = true, "mgmt-cluster", nil
	for i := range 36 {
		id.namespaces = append(id.namespaces, fmt.Sprintf("team-%02d", i))
	}
	policy := contractSample(t, "admins")
	policy.SetNamespace("team-00")
	policy.SetGeneration(1)
	policy.Object["status"] = fields{"observedGeneration": 1, "conditions": []any{fields{"type": "Accepted", "status": "True", "observedGeneration": 1}}}
	var empty atomic.Bool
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
		if empty.Load() {
			respond(w, fields{"kind": "HTTPRouteList", "apiVersion": "gateway.networking.k8s.io/v1", "items": []any{}})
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
	original := get("/api/runtime", 200).Body.String()
	if strings.Contains(original, "team-35") {
		t.Fatal("runtime leaked namespace list")
	}
	id.namespaces = id.namespaces[:35]
	if get("/api/runtime", 200).Body.String() == original {
		t.Fatal("runtime did not invalidate inventory")
	}
	id.namespaces = id.namespaces[:36]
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
		if tc.ns == "team-00" {
			empty.Store(true)
			if get(path, 200).Body.String() != resp.Body.String() {
				t.Fatal("policy failure disclosed hidden rows")
			}
			empty.Store(false)
		}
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

func TestWatchRecovery(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	id := &Identity{fine: true, namespaces: []string{"red", "blue"}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{managementPolicies: "EnterpriseAgentgatewayRBACPolicyList"})
	var recovered atomic.Bool
	first := watch.NewRaceFreeFake()
	second := watch.NewRaceFreeFake()
	var attempts atomic.Int32
	client.PrependWatchReactor("*", func(action clienttesting.Action) (bool, watch.Interface, error) {
		if action.GetNamespace() != "blue" {
			return false, nil, nil
		}
		if attempts.Add(1) == 1 {
			return true, first, nil
		}
		return true, second, nil
	})
	client.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if !recovered.Load() && action.GetNamespace() == "red" {
			return true, nil, errors.New("offline")
		}
		return false, nil, nil
	})
	op := Operator{Client: client}
	if (&Identity{fine: true, namespaces: []string{"red"}}).StartPolicyWatches(ctx, op) == nil {
		t.Fatal("started without a readable policy namespace")
	}
	check(t, id.StartPolicyWatches(ctx, op))
	watched := func(ns string) bool {
		for _, a := range client.Actions() {
			if a.GetVerb() == "watch" && a.GetNamespace() == ns {
				return true
			}
		}
		return false
	}
	eventually(t, func() bool { return watched("blue") })
	recovered.Store(true)
	eventually(t, func() bool { return watched("red") })
	first.Stop()
	eventually(t, func() bool { return attempts.Load() >= 2 })

	// Events enqueue status reconciliation only. Replays cannot restore a removed
	// namespace, duplicate a grant or bypass a fresh read of its status.
	policy := contractSample(t, "admins")
	policy.SetNamespace("blue")
	policy.SetGeneration(1)
	store := client.Resource(managementPolicies).Namespace("blue")
	waitForGeneration := func(generation int64) {
		eventually(t, func() bool {
			current, err := store.Get(ctx, policy.GetName(), metav1.GetOptions{})
			check(t, err)
			status, err := statusOf(current)
			check(t, err)
			return status.ObservedGeneration == generation && len(status.Conditions) == 1 && status.Conditions[0].Status == metav1.ConditionTrue && status.Conditions[0].ObservedGeneration == generation
		})
	}
	policy.SetResourceVersion("1")
	_, err := store.Create(ctx, policy, metav1.CreateOptions{})
	check(t, err)
	second.Add(policy.DeepCopy())
	second.Add(policy.DeepCopy())
	api := API{Identity: id, Operator: op}
	caller := subject{user: "alice", groups: []string{"platform-admins"}}
	checkAccess := func(want int) {
		gs, err := api.grantsFor(ctx, caller)
		check(t, err)
		if len(gs) != want {
			t.Fatal("unexpected grants", gs)
		}
	}
	waitForGeneration(1)
	checkAccess(1)
	api.Identity = &Identity{fine: true, namespaces: []string{"red"}}
	policy.SetGeneration(2)
	policy.SetResourceVersion("2")
	_, err = store.Update(ctx, policy, metav1.UpdateOptions{})
	check(t, err)
	second.Modify(policy.DeepCopy())
	waitForGeneration(2)
	checkAccess(0)
}
