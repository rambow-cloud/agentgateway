package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// The console reads inventory through the same resource contract as the
// gateway. Only these collections are readable, never arbitrary GVRs.
var inventory = map[string]schema.GroupVersionResource{
	"traffic.gateway": {Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways"},
	"traffic.route":   {Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"},
	"llm.provider":    {Group: "agentgateway.dev", Version: "v1alpha1", Resource: "agentgatewaybackends"},
	"llm.model":       {Group: "agentgateway.dev", Version: "v1alpha1", Resource: "agentgatewaymodels"},
}

type permissionCheck func(kind, verb, name string) bool

func respond(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func managementPermissions(allowed permissionCheck) map[string][]string {
	permissions := map[string][]string{}
	for kind := range resources {
		if !allowed(kind, "list", "") {
			continue
		}
		permissions[kind] = []string{"list"}
		if allowed(kind, "create", "") {
			permissions[kind] = append(permissions[kind], "create")
		}
	}
	return permissions
}

func (a API) runtime(w http.ResponseWriter, user string, allowed permissionCheck) {
	permissions := managementPermissions(allowed)
	for kind := range inventory {
		if allowed(kind, "list", "") {
			permissions[kind] = []string{"list"}
		}
	}
	if len(permissions) == 0 {
		http.Error(w, "No management access", http.StatusForbidden)
		return
	}
	governance := fields{"namespace": a.Namespace, "user": user, "permissions": permissions}
	if a.Identity != nil {
		// Invalidate all managed queries after a change of cluster or watch scope.
		key, _ := json.Marshal([]any{a.Identity.cluster, a.Identity.namespaces, a.Identity.fine})
		governance["inventoryRevision"] = fmt.Sprintf("%x", sha256.Sum256(key))
	}
	ui := fields{
		"gatewayMode": "managed", "configStoreMode": "readOnly",
		"governance": governance,
		"features": fields{
			"telemetry": false, "costManagement": a.CostManagement,
			"costManagementWrites": a.CostManagement && !a.DisableCostWrites,
			"catalog":              false, "configuration": false,
			"playground": a.Playground != "" && permissions["llm.model"] != nil,
		},
	}
	if a.Playground != "" {
		ui["clientSetup"] = fields{"llm": fields{"baseUrl": a.Playground}}
	}
	respond(w, fields{
		"user": fields{"subject": user, "canLogout": a.browserSession}, "build": fields{"version": "", "gitRevision": ""},
		"ui": ui,
		"config": fields{
			"llm":     permissions["llm.model"] != nil || permissions["llm.provider"] != nil,
			"traffic": permissions["traffic.gateway"] != nil || permissions["traffic.route"] != nil,
			"mcp":     false, "ui": true, "binds": false, "database": false, "endpoints": fields{},
		},
		"configReload": fields{"synchronized": true, "lastError": nil},
	})
}

// Never forward raw specs, annotations, inline credentials, headers or status
// messages. A model's match can differ from the resource name.
func projectInventory(kind string, o *object) fields {
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	name := o.GetName()
	v := fields{"name": name}
	switch kind {
	case "traffic.gateway":
		v["class"] = value(spec, "gatewayClassName")
		listeners := []fields{}
		for _, l := range objects(spec, "listeners") {
			listeners = append(listeners, fields{"name": l["name"], "protocol": l["protocol"], "port": l["port"], "hostname": l["hostname"]})
		}
		v["listeners"] = listeners
	case "traffic.route":
		v["gateways"] = refNames(spec, "parentRefs", o.GetNamespace())
		var backends []string
		for _, rule := range objects(spec, "rules") {
			backends = append(backends, refNames(rule, "backendRefs", o.GetNamespace())...)
		}
		v["backends"] = backends
	case "llm.model":
		if match := value(spec, "match", "model"); match != "" {
			v["name"] = match
		}
		v["gateways"] = refNames(spec, "parentRefs", o.GetNamespace())
		v["provider"] = value(spec, "provider")
		if visibility := value(spec, "visibility"); visibility != "" {
			v["visibility"] = strings.ToLower(visibility)
		}
	case "llm.provider":
		for _, key := range []string{"ai", "mcp", "static", "dynamicForwardProxy", "a2a", "aws"} {
			if spec[key] != nil {
				v["type"] = key
				break
			}
		}
	}
	return fields{"kind": kind, "id": name, "value": v, "source": "managed"}
}

func objects(spec fields, key string) []fields {
	list, _ := spec[key].([]any)
	result := make([]fields, 0, len(list))
	for _, item := range list {
		if obj, ok := item.(fields); ok {
			result = append(result, obj)
		}
	}
	return result
}

func refNames(spec fields, key, namespace string) []string {
	names := []string{}
	for _, ref := range objects(spec, key) {
		name := value(ref, "name")
		if ns := value(ref, "namespace"); ns != "" && ns != namespace {
			name = ns + "/" + name
		}
		names = append(names, name)
	}
	return names
}

func (a *API) listConfig(ctx context.Context, w http.ResponseWriter, kind, namespace string, allowed permissionCheck) {
	gvr, ok := inventory[kind]
	if !ok || !allowed(kind, "list", "") {
		http.Error(w, "Resource unavailable", http.StatusForbidden)
		return
	}
	scope := []string{a.Namespace}
	if a.Identity != nil {
		scope = a.Identity.namespaces
	}
	if namespace != "" {
		if len(validation.IsDNS1123Label(namespace)) != 0 || (!slices.Contains(scope, metav1.NamespaceAll) && !slices.Contains(scope, namespace)) {
			http.Error(w, "Namespace unavailable", http.StatusForbidden)
			return
		}
		scope = []string{namespace}
	}
	// Report policy failures identically for empty and hidden inventories.
	if kind == "traffic.route" && a.routeGrants != nil {
		if _, err := a.routeGrants(); err != nil {
			http.Error(w, "Could not load management policies", http.StatusServiceUnavailable)
			return
		}
	}
	rows := []fields{}
	lists, partial := a.scopedLists(ctx, gvr, scope, metav1.ListOptions{})
	if len(lists) == 0 || ctx.Err() != nil {
		http.Error(w, "Could not load inventory", http.StatusServiceUnavailable)
		return
	}
	for _, list := range lists {
		for i := range list.Items {
			obj := &list.Items[i]
			key := obj.GetNamespace() + "/" + obj.GetName()
			if a.Identity != nil && a.Identity.fine && kind == "traffic.route" && !allowed(kind, "get", key) {
				continue
			}
			row := projectInventory(kind, obj)
			row["namespace"], row["cluster"] = obj.GetNamespace(), "mgmt-cluster"
			if a.Identity != nil {
				row["cluster"] = a.Identity.cluster
			}
			row["apiVersion"], row["resourceKind"] = obj.GetAPIVersion(), obj.GetKind()
			row["uid"] = string(obj.GetUID())
			rows = append(rows, row)
		}
	}
	respond(w, fields{"resources": rows, "partial": partial || (kind == "traffic.route" && a.partialGrants)})
}

func (a *API) console(ctx context.Context, w http.ResponseWriter, r *http.Request, user string, allowed permissionCheck) bool {
	path := r.URL.Path
	switch {
	case path == "/api/runtime":
		a.runtime(w, user, allowed)
	case strings.HasPrefix(path, "/api/config/resources/"):
		a.listConfig(ctx, w, strings.TrimPrefix(path, "/api/config/resources/"), r.URL.Query().Get("namespace"), allowed)
	default:
		return false
	}
	return true
}
