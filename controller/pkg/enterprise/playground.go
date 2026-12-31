package enterprise

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kfields "k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A route can only supply a literal path on the administrator's listener.
// Do not turn regexes, query parameters, header matches or URLs into targets.
var literalPath = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*/?$`)

func chatPath(m fields) string {
	if method := value(m, "method"); method != "" && method != "POST" || len(objects(m, "headers"))+len(objects(m, "queryParams")) != 0 {
		return ""
	}
	const suffix = "/v1/chat/completions"
	path := value(m, "path", "value")
	if !literalPath.MatchString(path) {
		return ""
	}
	switch value(m, "path", "type") {
	case "Exact":
		if strings.HasSuffix(path, suffix) {
			return path
		}
	case "", "PathPrefix":
		path = strings.TrimSuffix(path, "/")
		for _, ending := range []string{suffix, "/v1/chat", "/v1"} {
			if strings.HasSuffix(path, ending) {
				return strings.TrimSuffix(path, ending) + suffix
			}
		}
		return path + suffix
	}
	return ""
}

// A listener may resolve a request to a different, more specific route.
// Index all accepted routes before filtering for the viewer. An empty owner
// means multiple routes can match. Non-literal matches block conservatively.
func playgroundPaths(lists []*unstructured.UnstructuredList, origin string, scope visibility, candidatePath func(fields) string) map[string][]string {
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || origin != "https://"+endpoint.Host {
		return nil
	}
	exact, prefix := map[string]string{}, map[string]string{}
	record := func(index map[string]string, path, uid string) {
		if old, ok := index[path]; ok && old != uid {
			uid = ""
		}
		index[path] = uid
	}
	paths := map[string][]string{}
	for _, list := range lists {
		for i := range list.Items {
			route := &list.Items[i]
			spec, _ := route.Object["spec"].(fields)
			status, _ := route.Object["status"].(fields)
			reqHost := strings.ToLower(endpoint.Hostname())
			if hosts, _ := spec["hostnames"].([]any); len(hosts) > 0 && !slices.ContainsFunc(hosts, func(v any) bool {
				host, _ := v.(string)
				host = strings.ToLower(host)
				return reqHost == host || (len(host) > 2 && strings.HasPrefix(host, "*.") && strings.HasSuffix(reqHost, host[1:]))
			}) {
				continue
			}
			accepted, resolved := false, false
			for _, p := range routeParents(route, spec, status, scope) {
				c, _ := p["conditions"].(fields)
				if c["Accepted"] == "True" {
					accepted = true
					resolved = resolved || c["ResolvedRefs"] == "True"
				}
			}
			if !accepted {
				continue
			}
			uid := string(route.GetUID())
			for _, rule := range objects(spec, "rules") {
				matches := objects(rule, "matches")
				if len(matches) == 0 {
					matches = []fields{{}}
				}
				for _, m := range matches {
					if method := value(m, "method"); method != "" && method != "POST" {
						continue
					}
					path := value(m, "path", "value")
					switch value(m, "path", "type") {
					case "Exact":
						record(exact, path, uid)
					case "", "PathPrefix":
						record(prefix, strings.TrimSuffix(path, "/"), uid)
					default:
						record(prefix, "", uid)
					}
					if resolved && route.GetDeletionTimestamp() == nil && len(objects(rule, "backendRefs")) > 0 {
						if candidate := candidatePath(m); candidate != "" && !slices.Contains(paths[uid], candidate) {
							paths[uid] = append(paths[uid], candidate)
						}
					}
				}
			}
		}
	}
	for uid, candidates := range paths {
		paths[uid] = slices.DeleteFunc(candidates, func(path string) bool {
			if owner, ok := exact[path]; ok && owner != uid {
				return true
			}
			for {
				if owner, ok := prefix[path]; ok && owner != uid {
					return true
				}
				if path == "" {
					return false
				}
				path = path[:strings.LastIndexByte(path, '/')]
			}
		})
	}
	return paths
}

func mcpPath(m fields) string {
	path := value(m, "path", "value")
	if path == "" || !literalPath.MatchString(path) || len(objects(m, "headers"))+len(objects(m, "queryParams")) != 0 {
		return ""
	}
	switch value(m, "path", "type") {
	case "", "Exact", "PathPrefix":
		return path
	}
	return ""
}

// Only the wizard's unambiguous, single-backend route shape is supported.
// Recheck the live target before each RPC, including requests in a session.
func (a API) mcpTarget(ctx context.Context, route *object, scope visibility, uid, revision string) bool {
	spec, _ := route.Object["spec"].(fields)
	rules := objects(spec, "rules")
	if len(rules) != 1 || len(objects(rules[0], "matches")) != 1 || len(objects(rules[0], "filters")) != 0 {
		return false
	}
	refs := objects(rules[0], "backendRefs")
	if len(refs) != 1 {
		return false
	}
	ref := refs[0]
	ns := cmp.Or(value(ref, "namespace"), route.GetNamespace())
	if !scope.visible(ns) || value(ref, "group") != enterpriseBackends.Group || value(ref, "kind") != "EnterpriseAgentgatewayBackend" || len(objects(ref, "filters")) != 0 {
		return false
	}
	// Inventory service accounts only have list permission for backends.
	selector := kfields.OneTermEqualSelector("metadata.name", value(ref, "name"))
	backends, err := a.Client.Resource(enterpriseBackends).Namespace(ns).List(ctx, metav1.ListOptions{FieldSelector: selector.String()})
	if err != nil || len(backends.Items) != 1 {
		return false
	}
	backend := &backends.Items[0]
	if backend.GetName() != value(ref, "name") || uid == "" || string(backend.GetUID()) != uid || revision == "" || backend.GetResourceVersion() != revision || backend.GetDeletionTimestamp() != nil {
		return false
	}
	target, _ := backend.Object["spec"].(fields)
	return target["entMcp"] != nil || target["mcp"] != nil
}

type toolRPC struct {
	Version string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (rpc toolRPC) valid() bool {
	if rpc.Version != "2.0" {
		return false
	}
	switch rpc.Method {
	case "initialize", "tools/list", "tools/call":
		return rpc.ID != nil
	case "notifications/initialized":
		return rpc.ID == nil
	default:
		return false
	}
}

func (a API) playground(ctx context.Context, w http.ResponseWriter, r *http.Request, allowed permissionCheck) {
	q := r.URL.Query()
	ns, name := q.Get("namespace"), q.Get("name")
	if a.Identity == nil || a.Playground == "" || !allowed("llm.model", "list", "") || !allowed("traffic.route", "list", "") || !allowed("traffic.gateway", "list", "") ||
		len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || a.Identity.fine && !allowed("traffic.route", "get", ns+"/"+name) {
		http.Error(w, "Route unavailable", 409)
		return
	}
	scope := visibility{namespaces: a.Identity.namespaces, gateways: true}
	if !scope.visible(ns) {
		http.Error(w, "Route unavailable", 409)
		return
	}
	lists, failed := a.scopedLists(ctx, inventory["traffic.route"], scope.namespaces, metav1.ListOptions{})
	if failed || ctx.Err() != nil {
		http.Error(w, "Unable to verify route", 503)
		return
	}
	path, uid := q.Get("path"), q.Get("uid")
	var current *object
	for _, list := range lists {
		for i := range list.Items {
			route := &list.Items[i]
			if route.GetName() == name && route.GetNamespace() == ns && string(route.GetUID()) == uid && route.GetResourceVersion() == q.Get("revision") {
				current = route
			}
		}
	}
	mcp := r.URL.Path == "/api/playground/mcp"
	candidate := chatPath
	if mcp {
		candidate = mcpPath
	}
	if current == nil || !slices.Contains(playgroundPaths(lists, a.Playground, scope, candidate)[uid], path) || mcp && (!allowed("llm.provider", "list", "") || !a.mcpTarget(ctx, current, scope, q.Get("backendUID"), q.Get("backendRevision"))) {
		http.Error(w, "Route unavailable or changed", 409)
		return
	}
	if r.URL.Path == "/api/playground/connect" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var input struct {
		JsonRPC  json.RawMessage
		Model    string
		Messages []json.RawMessage
	}
	var rpc toolRPC
	if mcp {
		if err != nil || json.Unmarshal(data, &rpc) != nil || !rpc.valid() {
			http.Error(w, "Invalid tool request", 400)
			return
		}
		// Forward only the validated envelope, never a second method or batch.
		data, _ = json.Marshal(rpc)
	} else if err != nil || json.Unmarshal(data, &input) != nil || input.JsonRPC != nil || input.Model == "" || len(input.Messages) == 0 {
		http.Error(w, "Invalid chat request", 400)
		return
	}
	// The API lookup deadline is intentionally shorter than the completion.
	stream, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	up, err := http.NewRequestWithContext(stream, "POST", a.Playground+path, bytes.NewReader(data))
	if err != nil {
		http.Error(w, "Invalid gateway endpoint", 503)
		return
	}
	up.Header.Set("Content-Type", "application/json")
	if mcp {
		up.Header.Set("Accept", "application/json, text/event-stream")
		if rpc.Method != "initialize" {
			if session := r.Header.Get("Mcp-Session-Id"); session != "" {
				up.Header.Set("Mcp-Session-Id", session)
			}
			if version := r.Header.Get("MCP-Protocol-Version"); version != "" {
				if _, err := time.Parse(time.DateOnly, version); err != nil {
					http.Error(w, "Invalid MCP protocol version", http.StatusBadRequest)
					return
				}
				up.Header.Set("MCP-Protocol-Version", version)
			}
		}
	}
	if key := r.Header.Get("X-Inference-Key"); key != "" {
		up.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{Transport: a.playgroundTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(up)
	if err != nil {
		http.Error(w, "Gateway request failed", 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		http.Error(w, "Inference access denied", 403)
		return
	}
	if mcp && (resp.StatusCode == 400 || resp.StatusCode == 404 || resp.StatusCode == 500) {
		body := mcpErrorBody(resp.Body)
		if up.Header.Get("Mcp-Session-Id") != "" && sessionEnded(resp.StatusCode, body) {
			http.Error(w, "MCP session ended", http.StatusGone)
			return
		}
		if resp.StatusCode != 404 && elicitationChallenge(body) {
			// The gateway can supply an arbitrary URL. Never follow or reflect it.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"elicitation_required"}`)
			return
		}
	}
	if resp.StatusCode == 400 || resp.StatusCode == 404 || resp.StatusCode == 422 {
		http.Error(w, "Model or request unavailable", 422)
		return
	}
	if mcp && rpc.Method == "notifications/initialized" && resp.StatusCode == 202 {
		w.WriteHeader(202)
		return
	}
	format, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || format != "application/json" && format != "text/event-stream" {
		http.Error(w, "Invalid gateway response", 502)
		return
	}
	if mcp {
		if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
			w.Header().Set("Mcp-Session-Id", id)
		}
	}
	w.Header().Set("Content-Type", format)
	rc := http.NewResponseController(w)
	buf := make([]byte, 16384)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, e := w.Write(buf[:n]); e != nil {
				return
			}
			if e := rc.Flush(); e != nil && !errors.Is(e, http.ErrNotSupported) {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func mcpErrorBody(body io.Reader) []byte {
	data, err := io.ReadAll(io.LimitReader(body, 4097))
	if err != nil || len(data) > 4096 {
		return nil
	}
	return data
}

// Stateful targets can invalidate a session after a grant changes. Never
// replay a tool call or infer the grant state from a transport error.
func sessionEnded(status int, body []byte) bool {
	if status == 404 {
		return strings.TrimSpace(string(body)) == "session not found"
	}
	var rpc struct {
		Version string `json:"jsonrpc"`
		Error   struct {
			Code    int
			Message string
		}
	}
	return status == 500 && json.Unmarshal(body, &rpc) == nil && rpc.Version == "2.0" &&
		rpc.Error.Code == -32603 && rpc.Error.Message == "failed to send message"
}

// Interactive elicitation is a gateway HTTP challenge, not a JSON-RPC tool
// call. A credential can be granted out of band. Never replay the request.
func elicitationChallenge(data []byte) bool {
	var challenge struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(data, &challenge) != nil {
		return false
	}
	u, err := url.Parse(challenge.URL)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && u.Path == "/elicitations" && u.RawPath == "" && u.RawQuery == "" && u.Fragment == ""
}
