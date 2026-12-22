package enterprise

import (
	"cmp"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Keep only current status facts. Controller messages, match values from
// headers or queries, and arbitrary filters can contain credentials.
func observed(data fields, generation int64) fields {
	status := fields{}
	for _, c := range objects(data, "conditions") {
		if c["observedGeneration"] != generation {
			continue
		}
		switch key := value(c, "type"); key {
		case "Accepted", "Programmed", "ResolvedRefs", "Attached":
			status[key] = c["status"]
			if c["status"] == "False" || c["reason"] == "PartiallyValid" {
				status[key+"Reason"] = c["reason"]
			}
		}
	}
	return status
}

func gatewayDetails(o *object, spec, status fields) fields {
	listeners := []fields{}
	for _, l := range objects(spec, "listeners") {
		item := fields{"name": l["name"], "protocol": l["protocol"], "port": l["port"], "hostname": l["hostname"]}
		for _, s := range objects(status, "listeners") {
			if s["name"] == l["name"] {
				item["conditions"] = observed(s, o.GetGeneration())
				break
			}
		}
		listeners = append(listeners, item)
	}
	addresses := []string{}
	for _, a := range objects(status, "addresses") {
		if address := value(a, "value"); address != "" {
			addresses = append(addresses, address)
		}
	}
	return fields{"name": o.GetName(), "class": value(spec, "gatewayClassName"), "conditions": observed(status, o.GetGeneration()), "addresses": addresses, "listeners": listeners}
}

type visibility struct {
	route              func(string) bool
	scopedRoutes       bool
	partialEndpoints   bool
	endpoints          map[string][]fields
	namespaces         []string
	gateways, backends bool
}

func (v visibility) visible(namespace string) bool {
	return slices.Contains(v.namespaces, metav1.NamespaceAll) || slices.Contains(v.namespaces, namespace)
}

func routeParents(o *object, spec, status fields, scope visibility) []fields {
	var parents []fields
	if !scope.gateways {
		return parents
	}
	for _, ref := range objects(spec, "parentRefs") {
		ns := cmp.Or(value(ref, "namespace"), o.GetNamespace())
		if !scope.visible(ns) || cmp.Or(value(ref, "kind"), "Gateway") != "Gateway" || cmp.Or(value(ref, "group"), "gateway.networking.k8s.io") != "gateway.networking.k8s.io" {
			continue
		}
		item := parentDetails(o, status, ref, ns, "Gateway")
		parents = append(parents, item)
	}
	return parents
}

func routeMatch(m fields) string {
	path, _ := m["path"].(fields)
	pattern := cmp.Or(value(path, "type"), "PathPrefix") + ": " + cmp.Or(value(path, "value"), "/")
	if method := value(m, "method"); method != "" {
		pattern = method + " " + pattern
	}
	for _, key := range []string{"headers", "queryParams"} {
		var names []string
		for _, pair := range objects(m, key) {
			names = append(names, value(pair, "name"))
		}
		if len(names) > 0 {
			pattern += " · " + key + ": " + strings.Join(names, ", ")
		}
	}
	return pattern
}

func routeDetails(o *object, spec, status fields, scope visibility) fields {
	parents := routeParents(o, spec, status, scope)
	var gateways, backends []string
	for _, p := range parents {
		c, _ := p["conditions"].(fields)
		if c["Accepted"] == "True" {
			gateways = append(gateways, qualified(p, o.GetNamespace()))
		}
	}
	rules := []fields{}
	for _, r := range objects(spec, "rules") {
		var matches []string
		for _, m := range objects(r, "matches") {
			matches = append(matches, routeMatch(m))
		}
		if len(matches) == 0 {
			matches = []string{routeMatch(nil)}
		}
		destinations := []fields{}
		for _, ref := range objects(r, "backendRefs") {
			ns := cmp.Or(value(ref, "namespace"), o.GetNamespace())
			if !scope.backends || !scope.visible(ns) {
				continue
			}
			weight := ref["weight"]
			if weight == nil {
				weight = int64(1)
			}
			destinations = append(destinations, fields{"name": ref["name"], "namespace": ns, "weight": weight, "port": ref["port"], "kind": cmp.Or(value(ref, "kind"), "Service"), "group": value(ref, "group")})
			backends = append(backends, qualified(ref, o.GetNamespace()))
		}
		rules = append(rules, fields{"name": r["name"], "matches": matches, "destinations": destinations})
	}
	return fields{"name": o.GetName(), "hostnames": spec["hostnames"], "parents": parents, "gateways": gateways, "backends": backends, "rules": rules}
}

func qualified(ref fields, namespace string) string {
	if ns := value(ref, "namespace"); ns != "" && ns != namespace {
		return ns + "/" + value(ref, "name")
	}
	return value(ref, "name")
}

func parentDetails(o *object, status, ref fields, ns, kind string) fields {
	return controllerParentDetails(o, status, ref, ns, kind, gatewayController)
}

func controllerParentDetails(o *object, status, ref fields, ns, kind, controller string) fields {
	item := fields{"kind": kind, "namespace": ns, "name": ref["name"], "sectionName": ref["sectionName"], "port": ref["port"]}
	for _, parent := range objects(status, "parents") {
		actual, _ := parent["parentRef"].(fields)
		if actual["name"] != ref["name"] || cmp.Or(value(actual, "namespace"), o.GetNamespace()) != ns ||
			actual["sectionName"] != ref["sectionName"] || actual["port"] != ref["port"] ||
			cmp.Or(value(actual, "kind"), "Gateway") != kind || cmp.Or(value(actual, "group"), "gateway.networking.k8s.io") != "gateway.networking.k8s.io" {
			continue
		}
		if value(parent, "controllerName") != controller {
			continue
		}
		item["conditions"] = observed(parent, o.GetGeneration())
		break
	}
	return item
}
