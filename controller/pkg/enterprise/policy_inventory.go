package enterprise

import "cmp"

var enterprisePolicies = managementPolicies.GroupVersion().WithResource("enterpriseagentgatewaypolicies")

// Only expose attachment metadata. Even read-only traffic blocks can contain
// credentials, CEL expressions, arbitrary request headers or imported secrets.
func policyDetails(o *object, spec, status fields, scope visibility) fields {
	target := func(ref fields, selector bool) fields {
		ns := cmp.Or(value(ref, "namespace"), o.GetNamespace())
		if !scope.visible(ns) {
			return nil
		}
		kind, group, name := value(ref, "kind"), value(ref, "group"), value(ref, "name")
		const gateway = "gateway.networking.k8s.io"
		switch {
		case group == gateway && kind == "Gateway":
			if !scope.gateways {
				return nil
			}
		case group == gateway && kind == "HTTPRoute":
			if scope.route == nil || selector && scope.scopedRoutes || !selector && !scope.route(ns+"/"+name) {
				return nil
			}
		case group == "" && kind == "Service", group == "agentgateway.dev" && kind == "AgentgatewayBackend", group == enterpriseBackends.Group && kind == "EnterpriseAgentgatewayBackend":
			if !scope.backends {
				return nil
			}
		default:
			return nil
		}
		result := fields{"group": group, "kind": kind, "namespace": ns}
		for _, key := range []string{"name", "sectionName", "port", "matchLabels"} {
			if v, ok := ref[key]; ok {
				result[key] = v
			}
		}
		return result
	}
	view := fields{}
	for _, k := range []string{"targetRefs", "targetSelectors"} {
		var refs []fields
		for _, r := range objects(spec, k) {
			if t := target(r, k == "targetSelectors"); t != nil {
				refs = append(refs, t)
			}
		}
		if len(refs) > 0 {
			view[k] = refs
		}
	}
	for _, k := range []string{"strategy", "importScope"} {
		if v, ok := spec[k]; ok {
			view[k] = v
		}
	}
	var imports []fields
	for _, r := range objects(spec, "imports") {
		imports = append(imports, fields{"kind": r["kind"]})
	}
	if len(imports) > 0 {
		view["imports"] = imports
	}
	for _, layer := range []string{"frontend", "traffic", "backend"} {
		if settings, ok := spec[layer].(fields); ok {
			keys := fields{}
			for k := range settings {
				keys[k] = "[redacted]"
			}
			view[layer] = keys
		}
	}
	var ancestors []fields
	for _, a := range objects(status, "ancestors") {
		ref, _ := a["ancestorRef"].(fields)
		r := target(ref, false)
		// The native controller groups all unresolved attachments in a synthetic
		// StatusSummary. The API server may default its kind to Gateway.
		if ref["group"] == "agentgateway.dev" && ref["name"] == "StatusSummary" && value(ref, "namespace") == "" {
			r = fields{"group": "agentgateway.dev", "name": "StatusSummary"}
		}
		if r != nil {
			ancestors = append(ancestors, fields{"ancestorRef": r, "controllerName": a["controllerName"], "conditions": observed(a, o.GetGeneration())})
		}
	}
	return fields{"spec": view, "status": fields{"ancestors": ancestors}}
}
