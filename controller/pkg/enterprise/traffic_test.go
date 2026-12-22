package enterprise

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTrafficVisibility(t *testing.T) {
	route := &object{}
	check(t, json.Unmarshal([]byte(`{
 "apiVersion":"gateway.networking.k8s.io/v1","kind":"HTTPRoute","metadata":{"namespace":"red","name":"chat","generation":2},
 "spec":{"parentRefs":[{"name":"ingress","sectionName":"public"},{"namespace":"restricted","name":"private-parent"}],
 "rules":[{"matches":[{"method":"POST","headers":[{"name":"X-Token","value":"private-token"}],"queryParams":[{"name":"key","value":"private-query"}]}],
 "backendRefs":[{"name":"service","port":80,"weight":0},{"name":"fallback"},{"namespace":"restricted","name":"private-backend"}]}]},
 "status":{"parents":[{"controllerName":"agentgateway.dev/agentgateway","parentRef":{"name":"ingress","sectionName":"public"},
 "conditions":[{"type":"Accepted","observedGeneration":2,"status":"True","message":"private-message"},{"type":"ResolvedRefs","observedGeneration":2,"status":"False","reason":"BackendNotFound"}]}]}}`), route))
	read := func(scope visibility) string {
		data, err := json.Marshal(projectInventory("traffic.route", route, scope))
		check(t, err)
		if strings.Contains(string(data), "private") {
			t.Fatal(string(data))
		}
		return string(data)
	}
	if denied := read(visibility{namespaces: []string{"red"}}); strings.Contains(denied, "ingress") || strings.Contains(denied, "service") {
		t.Fatal(denied)
	}
	scope := visibility{namespaces: []string{"red"}, gateways: true, backends: true}
	body := read(scope)
	for _, want := range []string{"BackendNotFound", `"gateways":["ingress"]`, `"weight":0`, `"weight":1`, "POST PathPrefix: /", "X-Token"} {
		if !strings.Contains(body, want) {
			t.Fatal(want, body)
		}
	}
	route.SetGeneration(3)
	if stale := read(scope); strings.Contains(stale, "BackendNotFound") || strings.Contains(stale, `"gateways":["ingress"]`) {
		t.Fatal(stale)
	}
}
