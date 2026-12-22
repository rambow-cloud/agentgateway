package enterprise

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPlaygroundStream(t *testing.T) {
	if os.Getenv("AGW_TEST_BROWSER") != "1" {
		t.Skip("set AGW_TEST_BROWSER=1")
	}
	ctx := t.Context()
	client := contractCluster(t)
	issuer, id := testIdentity(t)
	id.namespaces, id.cluster = []string{"agentgateway-system"}, "mgmt-cluster"
	api := API{Identity: id, Operator: Operator{Client: client, Namespace: id.namespaces[0]}}
	model := contractSample(t, "model")
	model.Object["spec"].(fields)["match"] = fields{"model": "team/fast"}
	_, err := api.namespaced(enterpriseModels).Create(ctx, model, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "POST")
		if r.Method == "OPTIONS" {
			return
		}
		var body struct {
			Model    string
			Stream   bool
			Messages []struct{ Content string }
		}
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/chat/completions" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer inference-only" || r.Referer() != "" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "team/fast" || !body.Stream || len(body.Messages) == 0 {
			t.Error("invalid inference destination, credentials or request")
			http.Error(w, "invalid request", 400)
			return
		}
		prompt := body.Messages[len(body.Messages)-1].Content
		if prompt == "deny" {
			http.Error(w, "private diagnostic", 403)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"First\"}}]}\n\n")
		w.(http.Flusher).Flush()
		if prompt == "cancel" {
			select {
			case <-r.Context().Done():
			case <-time.After(8 * time.Second):
				t.Error("request was not cancelled")
			}
			return
		}
		time.Sleep(time.Second)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" response\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
	}))
	defer gateway.Close()
	token := issuer.sign(fields{"preferred_username": "alice", "Groups": []string{"readers"}})
	disabled := bearerUI(t, api, token)
	api.Playground = gateway.URL
	if out, err := exec.CommandContext(ctx, "node", "playground.cjs", bearerUI(t, api, token), gateway.URL, disabled).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
