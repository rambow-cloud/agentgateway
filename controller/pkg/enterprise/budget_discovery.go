package enterprise

import (
	"cmp"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

const gatewayGroup = "gateway.networking.k8s.io"
const gatewayController = "agentgateway.dev/agentgateway"

type targetKey struct {
	kind, namespace, name, section string
	port                           int64
}

type enforcement struct {
	gateways       sets.Set[types.NamespacedName]
	budgets        sets.Set[types.NamespacedName]
	blockUnmatched bool
	problems       []string
}

// A complete informer snapshot. Policy targets are namespace-local, whereas
// the budget namespace selector is evaluated against the whole cluster.
type budgetInputs struct {
	namespaces, classes, gateways, routes, policies, budgets []*object
}

type budgetIndex struct {
	targets  map[targetKey]sets.Set[types.NamespacedName]
	policies map[types.NamespacedName]*enforcement
}

func identityOf(o *object) types.NamespacedName {
	return types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
}

func budgetNamespaces(ns string, config fields, namespaces []*object) (sets.Set[string], error) {
	raw, found, err := unstructured.NestedMap(config, "discovery", "namespaces")
	if err != nil {
		return nil, err
	}
	if !found || raw["from"] == "Same" {
		return sets.New(ns), nil
	}
	var selector labels.Selector
	switch raw["from"] {
	case "All":
		selector = labels.Everything()
	case "Selector":
		data, ok := raw["selector"].(fields)
		if !ok {
			return nil, fmt.Errorf("missing namespace selector")
		}
		var spec metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(data, &spec, true); err != nil {
			return nil, err
		}
		selector, err = metav1.LabelSelectorAsSelector(&spec)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown budget namespace discovery mode")
	}
	result := sets.New[string]()
	for _, item := range namespaces {
		if item.GetDeletionTimestamp() == nil && selector.Matches(labels.Set(item.GetLabels())) {
			result.Insert(item.GetName())
		}
	}
	return result, nil
}

func managedGateways(classes, gateways []*object) map[types.NamespacedName]*object {
	owned := sets.New[string]()
	for _, class := range classes {
		if class.GetDeletionTimestamp() == nil && value(class.Object, "spec", "controllerName") == gatewayController {
			owned.Insert(class.GetName())
		}
	}
	result := map[types.NamespacedName]*object{}
	for _, gw := range gateways {
		if gw.GetDeletionTimestamp() == nil && owned.Has(value(gw.Object, "spec", "gatewayClassName")) {
			result[identityOf(gw)] = gw
		}
	}
	return result
}

func sectionExists(target *object, ref fields) bool {
	section := value(ref, "sectionName")
	if section == "" && ref["port"] == nil {
		return true
	}
	key := "listeners"
	if target.GetKind() == "HTTPRoute" {
		key = "rules"
	}
	spec, _ := target.Object["spec"].(fields)
	return slices.ContainsFunc(objects(spec, key), func(item fields) bool {
		return (section == "" || item["name"] == section) && (ref["port"] == nil || item["port"] == ref["port"])
	})
}

func routeGateways(route *object, owned map[types.NamespacedName]*object) sets.Set[types.NamespacedName] {
	result := sets.New[types.NamespacedName]()
	spec, _ := route.Object["spec"].(fields)
	status, _ := route.Object["status"].(fields)
	for _, ref := range objects(spec, "parentRefs") {
		if cmp.Or(value(ref, "group"), gatewayGroup) != gatewayGroup || cmp.Or(value(ref, "kind"), "Gateway") != "Gateway" {
			continue
		}
		parent := types.NamespacedName{Namespace: cmp.Or(value(ref, "namespace"), route.GetNamespace()), Name: value(ref, "name")}
		gw := owned[parent]
		if gw == nil || !sectionExists(gw, ref) {
			continue
		}
		details := parentDetails(route, status, ref, parent.Namespace, "Gateway")
		conditions, _ := details["conditions"].(fields)
		if conditions["Accepted"] == "True" {
			result.Insert(parent)
		}
	}
	return result
}

// Rebuild from current objects instead of mutating edges on watch events.
// Deleting one of several policies on a target keeps the rest intact.
func (in budgetInputs) build() budgetIndex {
	result := budgetIndex{map[targetKey]sets.Set[types.NamespacedName]{}, map[types.NamespacedName]*enforcement{}}
	owned := managedGateways(in.classes, in.gateways)
	for _, policy := range in.policies {
		config, found, err := unstructured.NestedMap(policy.Object, "spec", "traffic", "entBudgetEnforcement")
		if policy.GetDeletionTimestamp() != nil || !found || err != nil {
			continue
		}
		id := identityOf(policy)
		entry := &enforcement{gateways: sets.New[types.NamespacedName](), budgets: sets.New[types.NamespacedName](), blockUnmatched: config["onNoMatchingBudget"] == "Block"}
		result.policies[id] = entry
		namespaces, err := budgetNamespaces(id.Namespace, config, in.namespaces)
		if err != nil {
			entry.problems = append(entry.problems, "invalid discovery.namespaces")
			continue
		}
		spec, _ := policy.Object["spec"].(fields)
		refs, selectors := objects(spec, "targetRefs"), objects(spec, "targetSelectors")
		if (len(refs) == 0) == (len(selectors) == 0) {
			entry.problems = append(entry.problems, "expected targetRefs or targetSelectors")
			continue
		}
		for i, ref := range slices.Concat(refs, selectors) {
			kind, section := value(ref, "kind"), value(ref, "sectionName")
			targets := in.gateways
			if kind == "HTTPRoute" {
				targets = in.routes
			}
			match, err := targetMatcher(ref, len(selectors) > 0)
			if err != nil {
				entry.problems = append(entry.problems, fmt.Sprintf("target %d: %s", i, err))
				continue
			}
			matched, attached := 0, 0
			for _, target := range targets {
				if target.GetDeletionTimestamp() != nil || target.GetNamespace() != id.Namespace || !match(target) {
					continue
				}
				matched++
				if !sectionExists(target, ref) {
					continue
				}
				if kind == "Gateway" {
					if owned[identityOf(target)] == nil {
						continue
					}
					entry.gateways.Insert(identityOf(target))
				} else {
					parents := routeGateways(target, owned)
					if parents.Len() == 0 {
						continue
					}
					entry.gateways.Insert(parents.UnsortedList()...)
				}
				port, _ := ref["port"].(int64)
				key := targetKey{kind, id.Namespace, target.GetName(), section, port}
				if result.targets[key] == nil {
					result.targets[key] = sets.New[types.NamespacedName]()
				}
				result.targets[key].Insert(id)
				attached++
			}
			if matched == 0 {
				entry.problems = append(entry.problems, fmt.Sprintf("target %d: no attached %s in namespace %s", i, kind, id.Namespace))
			} else if attached < matched {
				entry.problems = append(entry.problems, fmt.Sprintf("target %d: %d of %d %s targets not attached", i, matched-attached, matched, kind))
			}
		}
		if entry.gateways.Len() == 0 {
			continue
		}
		for _, b := range in.budgets {
			if b.GetDeletionTimestamp() == nil && namespaces.Has(b.GetNamespace()) {
				entry.budgets.Insert(identityOf(b))
			}
		}
	}
	return result
}

func targetMatcher(ref fields, selector bool) (func(*object) bool, error) {
	if ref["group"] != gatewayGroup || (ref["kind"] != "Gateway" && ref["kind"] != "HTTPRoute") || (ref["port"] != nil && (ref["kind"] != "Gateway" || ref["sectionName"] != nil)) || ref["namespace"] != nil {
		return nil, fmt.Errorf("expected a local Gateway or HTTPRoute target")
	}
	if !selector {
		name := value(ref, "name")
		return func(o *object) bool { return name != "" && o.GetName() == name }, nil
	}
	match, ok, err := unstructured.NestedStringMap(ref, "matchLabels")
	if err != nil || !ok {
		return nil, fmt.Errorf("invalid matchLabels")
	}
	labelsMatch, err := labels.ValidatedSelectorFromSet(match)
	if err != nil {
		return nil, err
	}
	return func(o *object) bool { return labelsMatch.Matches(labels.Set(o.GetLabels())) }, nil
}
