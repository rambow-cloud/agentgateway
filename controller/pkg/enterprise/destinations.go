package enterprise

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	services           = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	endpointSlices     = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
	enterpriseBackends = managementPolicies.GroupVersion().WithResource("enterpriseagentgatewaybackends")
	enterpriseModels   = managementPolicies.GroupVersion().WithResource("enterpriseagentgatewaymodels")
)

func publicHost(host string) string {
	if net.ParseIP(host) != nil || len(validation.IsDNS1123Subdomain(strings.ToLower(host))) == 0 {
		return host
	}
	return ""
}

func modelDetails(o *object, spec, status fields, scope visibility) fields {
	result := fields{"name": cmp.Or(value(spec, "match", "model"), o.GetName()), "provider": value(spec, "provider"), "visibility": strings.ToLower(cmp.Or(value(spec, "visibility"), "Public"))}
	if spec["virtualModel"] != nil {
		result["provider"] = "Virtual"
	}
	if u, err := url.Parse(value(spec, "baseURL")); err == nil && (u.Scheme == "https" || u.Scheme == "http") && publicHost(u.Hostname()) != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" {
		result["baseURL"] = u.String()
	}
	var names []string
	var listeners []fields
	for _, ref := range objects(spec, "parentRefs") {
		ns := cmp.Or(value(ref, "namespace"), o.GetNamespace())
		kind := cmp.Or(value(ref, "kind"), "Gateway")
		if !scope.visible(ns) || cmp.Or(value(ref, "group"), "gateway.networking.k8s.io") != "gateway.networking.k8s.io" {
			continue
		}
		switch kind {
		case "Gateway":
			if !scope.gateways {
				continue
			}
		case "HTTPRoute":
			if scope.route == nil || !scope.route(ns+"/"+value(ref, "name")) {
				continue
			}
		default:
			continue
		}
		if kind == "Gateway" {
			names = append(names, qualified(ref, o.GetNamespace()))
		}
		listeners = append(listeners, parentDetails(o, status, ref, ns, kind))
	}
	result["parents"], result["gateways"] = listeners, names
	return result
}

// EndpointSlices are joined to Services by namespace and service name.
// Never return Pod references, node metadata or unused endpoint properties.
func (a API) serviceEndpoints(ctx context.Context, scope []string) (map[string][]fields, bool) {
	lists, partial := a.scopedLists(ctx, endpointSlices, scope, metav1.ListOptions{})
	result := map[string][]fields{}
	for _, list := range lists {
		for i := range list.Items {
			o := &list.Items[i]
			key := o.GetNamespace() + "/" + o.GetLabels()["kubernetes.io/service-name"]
			ports := objects(o.Object, "ports")
			if len(ports) == 0 {
				ports = []fields{{}}
			}
			for _, ep := range objects(o.Object, "endpoints") {
				c, _ := ep["conditions"].(fields)
				addresses, _ := ep["addresses"].([]any)
				for _, addr := range addresses {
					host, _ := addr.(string)
					if publicHost(host) == "" {
						continue
					}
					for _, p := range ports {
						result[key] = append(result[key], fields{"host": host, "port": p["port"], "protocol": p["protocol"], "ready": c["ready"]})
					}
				}
			}
		}
	}
	return result, partial
}

func destinationDetails(o *object, spec, status fields, scope visibility) fields {
	result := fields{"name": o.GetName(), "conditions": observed(status, o.GetGeneration())}
	if o.GetKind() == "Service" {
		result["type"] = "Service"
		if scope.partialEndpoints {
			result["partialEndpoints"] = true
		}
		result["endpoints"] = scope.endpoints[o.GetNamespace()+"/"+o.GetName()]
		if host := publicHost(value(spec, "externalName")); host != "" {
			result["endpoints"] = []fields{{"host": host}}
		}
		return result
	}
	var endpoints []fields
	add := func(data fields, priority int) {
		host := publicHost(value(data, "host"))
		if host != "" {
			endpoints = append(endpoints, fields{"host": host, "port": data["port"], "priority": priority})
		}
		if !scope.backends {
			return
		}
		ref, _ := data["backendRef"].(fields)
		port := data["port"]
		if custom, ok := data["custom"].(fields); ok {
			ref, _ = custom["backendRef"].(fields)
			port = ref["port"]
		}
		group, kind := value(ref, "group"), cmp.Or(value(ref, "kind"), "Service")
		if name := value(ref, "name"); name != "" && (group == "" && kind == "Service" || group == "agentgateway.dev" && kind == "AgentgatewayBackend" || group == enterpriseBackends.Group && kind == "EnterpriseAgentgatewayBackend") {
			endpoints = append(endpoints, fields{"reference": kind + " / " + name, "port": port, "priority": priority})
		}
	}
	for _, kind := range []string{"ai", "entMcp", "mcp", "static", "dynamicForwardProxy", "a2a", "aws", "entBatch"} {
		data, ok := spec[kind].(fields)
		if !ok {
			continue
		}
		result["type"] = kind
		// Compare wizard output without disclosing CEL expressions or credentials.
		if scope.backends && o.GetKind() == "EnterpriseAgentgatewayBackend" && (kind == "static" || kind == "entMcp") {
			if data, err := json.Marshal(spec); err == nil {
				result["specDigest"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
		}
		switch kind {
		case "static":
			add(data, 0)
		case "ai":
			provider, _ := data["provider"].(fields)
			add(provider, 0)
			for i, g := range objects(data, "groups") {
				for _, p := range objects(g, "providers") {
					add(p, i)
				}
			}
		case "entMcp", "mcp":
			for _, target := range objects(data, "targets") {
				static, _ := target["static"].(fields)
				add(static, 0)
			}
		}
		break
	}
	result["endpoints"] = endpoints
	return result
}
