package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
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

// A listener may resolve a chat request to a different, more specific route.
// Index all accepted routes before filtering for the viewer. An empty owner
// means multiple routes can match. Non-literal matches block conservatively.
func playgroundPaths(lists []*unstructured.UnstructuredList, origin string, scope visibility) map[string][]string {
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
			if hosts, _ := spec["hostnames"].([]any); len(hosts) > 0 && !slices.ContainsFunc(hosts, func(v any) bool {
				host, _ := v.(string)
				return endpoint.Hostname() == host || strings.HasPrefix(host, "*.") && strings.HasSuffix(endpoint.Hostname(), host[1:])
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
						if candidate := chatPath(m); candidate != "" && !slices.Contains(paths[uid], candidate) {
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
	current := false
	for _, list := range lists {
		for i := range list.Items {
			route := &list.Items[i]
			if route.GetName() == name && route.GetNamespace() == ns && string(route.GetUID()) == uid && route.GetResourceVersion() == q.Get("revision") {
				current = true
			}
		}
	}
	if !current || !slices.Contains(playgroundPaths(lists, a.Playground, scope)[uid], path) {
		http.Error(w, "Route unavailable or changed", 409)
		return
	}
	if r.URL.Path == "/api/playground/connect" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var input struct {
		Model    string
		Messages []json.RawMessage
	}
	if err != nil || json.Unmarshal(data, &input) != nil || input.Model == "" || len(input.Messages) == 0 {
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
	if resp.StatusCode == 400 || resp.StatusCode == 404 || resp.StatusCode == 422 {
		http.Error(w, "Model or request unavailable", 422)
		return
	}
	format, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || format != "application/json" && format != "text/event-stream" {
		http.Error(w, "Invalid gateway response", 502)
		return
	}
	w.Header().Set("Content-Type", format)
	rc := http.NewResponseController(w)
	buf := make([]byte, 16384)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, e := w.Write(buf[:n]); e != nil || rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
