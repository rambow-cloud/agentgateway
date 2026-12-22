package enterprise

import (
	"errors"
	"k8s.io/client-go/dynamic"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// The browser tests compare generated manifests with this same published example.
func TestComposableAdmission(t *testing.T) {
	client, config := contractServer(t)
	data, err := os.ReadFile("../../../ui/tests/composable/petstore.yaml")
	check(t, err)
	resources := []schema.GroupVersionResource{enterpriseBackends, enterpriseBackends, inventory["traffic.route"], inventory["traffic.policy"]}
	docs := strings.Split(string(data), "\n---\n")
	require.Len(t, docs, len(resources))
	var route, backend *object
	for i, doc := range docs {
		o := &object{}
		check(t, yaml.Unmarshal([]byte(doc), o))
		created, err := client.Resource(resources[i]).Namespace(o.GetNamespace()).Create(t.Context(), o, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
		require.NoError(t, err, o.GetName())
		if i == 1 {
			backend = created
		}
		if i == 2 {
			route = created
		}
	}

	ctx := t.Context()
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{systemNS}, "mgmt-cluster"
	api := API{Operator: Operator{Namespace: systemNS, Client: client}, Identity: id}
	gateway := fields{"name": "agentgateway-proxy"}
	_, err = api.namespaced(inventory["traffic.gateway"]).Create(ctx, &object{Object: fields{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway", "metadata": gateway, "spec": fields{"gatewayClassName": "agentgateway", "listeners": []any{fields{"name": "http", "protocol": "HTTP", "port": int64(80)}}}}}, metav1.CreateOptions{})
	check(t, err)
	condition := func(key string) fields {
		return fields{"type": key, "status": "True", "reason": key, "message": "verified", "observedGeneration": route.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}
	}
	route.Object["status"] = fields{"parents": []any{fields{"parentRef": gateway, "controllerName": "agentgateway.dev/agentgateway", "conditions": []any{condition("Accepted"), condition("ResolvedRefs")}}}}
	route, err = api.namespaced(inventory["traffic.route"]).UpdateStatus(ctx, route, metav1.UpdateOptions{})
	check(t, err)
	token := issuer.sign(fields{"Groups": []string{"readers"}})
	upstream := petstoreGateway(t)
	api.Playground = upstream.URL
	api.playgroundTransport = upstream.Client().Transport
	// Reproduce the chart's list-only inventory permission in envtest.
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return rateTransport(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/enterpriseagentgatewaybackends/") {
				return nil, errors.New("named backend reads are not authorized")
			}
			return next.RoundTrip(r)
		})
	})
	api.Client = dynamic.NewForConfigOrDie(config)
	restricted := api
	fine := *id
	fine.fine = true
	restricted.Identity = &fine
	checkMcpAccess(t, api, restricted, token, route, backend)
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		return
	}
	withConnectors := api
	connectorID := *id
	connectorID.connectors = &connectorService{host: "identity.shared.svc:7778", transport: rateTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Header.Get("Authorization") != "Bearer "+token || r.Method != "GET" {
			t.Error("unexpected connector credentials or method")
		}
		switch r.URL.Path {
		case "/connectors/v1/targets":
			var rows []fields
			for _, target := range []string{"get-inventory", "get-pet-by-id"} {
				rows = append(rows, fields{
					"audience": petAudience + target, "connector": fields{"displayName": "Petstore"},
					"target": fields{"namespace": systemNS, "kind": "EnterpriseAgentgatewayBackend", "name": "petstore", "section": target},
					"grant":  fields{"status": "unauthorized"},
				})
			}
			respond(w, rows)
		case "/connectors/v1/grants":
			respond(w, []fields{})
		default:
			t.Error("unexpected connector API")
			w.WriteHeader(404)
		}
		return w.Result(), nil
	})}
	withConnectors.Identity = &connectorID
	if out, err := exec.CommandContext(ctx, "node", "composable.cjs", bearerUI(t, api, token), bearerUI(t, restricted, token), bearerUI(t, withConnectors, token)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
