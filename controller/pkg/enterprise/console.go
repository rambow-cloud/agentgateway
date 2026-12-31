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
	"traffic.policy":  {Group: "agentgateway.dev", Version: "v1alpha1", Resource: "agentgatewaypolicies"},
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
	if a.keyAccess() {
		permissions["virtualKeys"] = []string{"list"}
		if !a.DisableCostWrites && a.Identity.cluster != "" {
			permissions["virtualKeys"] = append(permissions["virtualKeys"], "create")
		}
	}
	if a.CostManagement && a.Identity != nil && a.caller.user != "" {
		// Native rows are authorized per entry, independently of legacy budgets.
		permissions["llm.budget"] = []string{"list"}
	}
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
			"connectors": a.Identity != nil && a.Identity.connectors != nil,
			"telemetry":  false, "costManagement": a.CostManagement,
			"dimensions":           a.CostManagement && a.Identity != nil && a.caller.coarse(true, false) != nil,
			"costManagementWrites": a.CostManagement && !a.DisableCostWrites,
			"quotaRequests":        a.CostManagement && a.Quota != nil,
			"catalog":              false, "configuration": false,
			"playgroundRoutes": a.Playground != "" && a.Identity != nil,
			"playground":       a.Playground != "" && permissions["llm.model"] != nil,
		},
	}
	if a.Identity != nil && a.Identity.directory != nil {
		ui["directorySubject"] = a.caller.actor.sub
	}
	if a.tracesEnabled() {
		features := ui["features"].(fields)
		features["telemetry"] = true
		features["spend"] = a.CostManagement
		features["logAccess"] = fields{"logs": true, "settings": false, "analytics": true, "ownLogs": false, "ownAnalytics": false,
			"tracePayloads": a.canReadTracePayloads(), "stream": false}
	}
	if a.mappingsEnabled() {
		ui["mappingSubject"] = a.caller.actor.sub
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
func projectInventory(kind string, o *object, scope visibility) fields {
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	name := o.GetName()
	var v fields
	status, _ := o.Object["status"].(fields)
	switch kind {
	case "traffic.policy":
		v = policyDetails(o, spec, status, scope)
	case "traffic.gateway":
		v = gatewayDetails(o, spec, status)
	case "traffic.route":
		v = routeDetails(o, spec, status, scope)
	case "llm.model":
		v = modelDetails(o, spec, status, scope)
	case "llm.provider":
		v = destinationDetails(o, spec, status, scope)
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
	refs := visibility{namespaces: scope, scopedRoutes: a.routeGrants != nil}
	withParents := kind == "llm.model" || kind == "traffic.policy"
	if kind == "traffic.route" || withParents {
		refs.gateways = allowed("traffic.gateway", "list", "")
	}
	if kind == "traffic.route" || kind == "traffic.policy" {
		refs.backends = allowed("llm.provider", "list", "")
	}
	routing := kind == "traffic.route" && a.Identity != nil && a.Playground != ""
	if namespace != "" {
		if len(validation.IsDNS1123Label(namespace)) != 0 || (!slices.Contains(scope, metav1.NamespaceAll) && !slices.Contains(scope, namespace)) {
			http.Error(w, "Namespace unavailable", http.StatusForbidden)
			return
		}
		if !routing {
			scope = []string{namespace}
		}
	}
	// Report policy failures identically for empty and hidden inventories.
	if (kind == "traffic.route" || withParents) && a.routeGrants != nil {
		if _, err := a.routeGrants(); err != nil {
			http.Error(w, "Could not load management policies", http.StatusServiceUnavailable)
			return
		}
	}
	rows := []fields{}
	lists, partial := a.scopedLists(ctx, gvr, scope, metav1.ListOptions{})
	if withParents && allowed("traffic.route", "list", "") {
		refs.route = func(name string) bool { return a.routeGrants == nil || allowed("traffic.route", "get", name) }
	}
	// Additional sources are available to OIDC users with the collection grant.
	// Legacy proxies continue to check a Kubernetes SAR for the original GVR.
	if a.Identity != nil {
		include := func(resource schema.GroupVersionResource) {
			extra, failed := a.scopedLists(ctx, resource, scope, metav1.ListOptions{})
			partial = partial || failed
			lists = append(lists, extra...)
		}
		switch kind {
		case "llm.provider":
			refs.backends = true
			include(enterpriseBackends)
			include(services)
			endpoints, failed := a.serviceEndpoints(ctx, scope)
			refs.endpoints, refs.partialEndpoints = endpoints, failed
			partial = partial || failed
		case "traffic.policy":
			include(enterprisePolicies)
		case "llm.model":
			include(enterpriseModels)
		}
	}
	if len(lists) == 0 || ctx.Err() != nil {
		http.Error(w, "Could not load inventory", http.StatusServiceUnavailable)
		return
	}
	var paths, mcpPaths map[string][]string
	if routing && !partial {
		paths = playgroundPaths(lists, a.Playground, refs, chatPath)
		if refs.backends {
			mcpPaths = playgroundPaths(lists, a.Playground, refs, mcpPath)
		}
	}
	for _, list := range lists {
		for i := range list.Items {
			obj := &list.Items[i]
			if namespace != "" && obj.GetNamespace() != namespace {
				continue
			}
			key := obj.GetNamespace() + "/" + obj.GetName()
			if a.Identity != nil && a.Identity.fine && kind == "traffic.route" && !allowed(kind, "get", key) {
				continue
			}
			row := projectInventory(kind, obj, refs)
			if routing {
				row["playgroundPaths"] = paths[string(obj.GetUID())]
				if paths := mcpPaths[string(obj.GetUID())]; len(paths) == 1 {
					row["mcpPath"] = paths[0]
				}
			}
			if routing || kind == "llm.provider" && a.Playground != "" && obj.GetKind() == "EnterpriseAgentgatewayBackend" {
				row["resourceVersion"] = obj.GetResourceVersion()
			}
			row["namespace"], row["cluster"] = obj.GetNamespace(), "mgmt-cluster"
			if a.Identity != nil {
				row["cluster"] = a.Identity.cluster
			}
			row["apiVersion"], row["resourceKind"] = obj.GetAPIVersion(), obj.GetKind()
			row["uid"] = string(obj.GetUID())
			rows = append(rows, row)
		}
	}
	respond(w, fields{"resources": rows, "partial": partial || a.partialGrants})
}

func (a *API) console(ctx context.Context, w http.ResponseWriter, r *http.Request, user string, allowed permissionCheck) bool {
	path := r.URL.Path
	switch {
	case path == "/api/runtime":
		a.runtime(w, user, allowed)
	case path == "/api/costs/reference-rates":
		a.currencyRates(ctx, w)
	case path == "/api/config/budget-window":
		a.previewBudgetWindow(w, r)
	case path == "/api/config/budget-namespaces":
		a.budgetNamespaceOptions(ctx, w)
	case path == "/api/config/resources/llm.budget":
		a.listBudgets(ctx, w, r.URL.Query().Get("namespace"))
	case strings.HasPrefix(path, "/api/config/resources/"):
		a.listConfig(ctx, w, strings.TrimPrefix(path, "/api/config/resources/"), r.URL.Query().Get("namespace"), allowed)
	default:
		return false
	}
	return true
}
