package enterprise

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

var managementPolicies = schema.GroupVersionResource{Group: "enterpriseagentgateway.solo.io", Version: "v1alpha1", Resource: "enterpriseagentgatewayrbacpolicies"}

const (
	allResources  = "agentgateway:*"
	httpRoutes    = "agentgateway:httproutes"
	budgets       = "agentgateway:budgets"
	budgetEntries = "agentgateway:budgets:entries"
	virtualKeys   = "agentgateway:virtual-keys"
	tracePayloads = "agentgateway:traces:payloads"
)

type condition struct {
	Attribute string   `json:"attribute"`
	Values    []string `json:"values"`
}
type conjunction struct {
	All []condition `json:"all"`
}
type grant struct {
	Name        string        `json:"name"`
	Resource    string        `json:"resource"`
	Access      string        `json:"accessLevel"`
	Constraints []conjunction `json:"constraints,omitempty"`
}
type policySpec struct {
	Principals []conjunction `json:"principals"`
	Grants     []grant       `json:"grants"`
}

func supports(resource, attribute string) bool {
	switch resource {
	case "":
		return attribute == "user" || attribute == "groups"
	case httpRoutes:
		return attribute == "cluster" || attribute == "namespace" || attribute == "name"
	case virtualKeys:
		return attribute == "namespace" || attribute == "user"
	case budgets, budgetEntries:
		return attribute == "namespace" || attribute == "name" || (resource == budgetEntries && attribute == "budgetResourceName") ||
			(strings.HasPrefix(attribute, "subject.") && len(attribute) > len("subject."))
	}
	return false
}

func validateConditions(resource string, alternatives []conjunction) error {
	if len(alternatives) == 0 {
		return errors.New("missing conditions")
	}
	for _, entry := range alternatives {
		if len(entry.All) == 0 {
			return errors.New("empty all")
		}
		for _, c := range entry.All {
			if !supports(resource, c.Attribute) || len(c.Values) == 0 || slices.Contains(c.Values, "") ||
				(strings.HasPrefix(c.Attribute, "subject.") && slices.Contains(c.Values, "*")) {
				return fmt.Errorf("invalid condition on %q", c.Attribute)
			}
		}
	}
	return nil
}

func supportedLevel(resource, access string) bool {
	switch resource {
	case allResources, budgets, virtualKeys:
		return access == "manage" || access == "view"
	case httpRoutes, budgetEntries, tracePayloads:
		return access == "view"
	}
	return false
}

// The API server validates structural rules. The product catalog also limits
// which operations and object attributes each grant may use.
func parsePolicy(p *object) (policySpec, error) {
	var spec policySpec
	data, _ := p.Object["spec"].(fields)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(data, &spec, true); err != nil {
		return policySpec{}, errors.New("invalid RBACPolicy spec")
	}
	if err := validateConditions("", spec.Principals); err != nil {
		return policySpec{}, err
	}
	if len(spec.Grants) == 0 {
		return policySpec{}, errors.New("missing grants")
	}
	names := map[string]bool{}
	for _, g := range spec.Grants {
		if g.Name == "" || names[g.Name] {
			return policySpec{}, errors.New("missing or duplicate grant name")
		}
		names[g.Name] = true
		if !supportedLevel(g.Resource, g.Access) {
			return policySpec{}, fmt.Errorf("unsupported access level %q for resource %q", g.Access, g.Resource)
		}
		if g.Constraints != nil {
			if err := validateConditions(g.Resource, g.Constraints); err != nil {
				return policySpec{}, err
			}
		}
	}
	return spec, nil
}

type policyStatus struct {
	ObservedGeneration int64              `json:"observedGeneration"`
	Conditions         []metav1.Condition `json:"conditions"`
}

func statusOf(p *object) (policyStatus, error) {
	var current policyStatus
	if raw, ok := p.Object["status"].(fields); ok {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &current); err != nil {
			return policyStatus{}, err
		}
	}
	return current, nil
}

// Empty WATCH_NAMESPACES selects the Kubernetes all-namespaces endpoint.
// Never interpret an empty element in a restricted set as cluster-wide access.
func watchNamespaces(raw, local string) ([]string, error) {
	if raw == "" {
		return []string{metav1.NamespaceAll}, nil
	}
	var result []string
	for _, ns := range append(strings.Split(raw, ","), local) {
		if len(validation.IsDNS1123Label(ns)) != 0 {
			return nil, errors.New("invalid WATCH_NAMESPACES")
		}
		if !slices.Contains(result, ns) {
			result = append(result, ns)
		}
	}
	return result, nil
}

// The UI owns management policy status. Keep the traffic controller's
// permissions separate and confined to its installation namespace.
func (id *Identity) StartPolicyWatches(ctx context.Context, o Operator) error {
	if id == nil || !id.fine {
		return nil
	}
	lists, _ := o.scopedLists(ctx, managementPolicies, id.namespaces, metav1.ListOptions{Limit: 1})
	if len(lists) == 0 {
		return errors.New("no readable policy namespace")
	}
	for _, ns := range id.namespaces {
		scope := o
		scope.Namespace = ns
		go scope.watch(ctx, scope.reconcileGrants, managementPolicies)
	}
	return nil
}

func (o Operator) reconcileGrants(ctx context.Context) error {
	client := o.namespaced(managementPolicies)
	list, err := client.List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var failures []error
	for i := range list.Items {
		p := &list.Items[i]
		if p.GetDeletionTimestamp() != nil {
			continue
		}
		current, err := statusOf(p)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		accepted := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: p.GetGeneration(), Reason: "Accepted", Message: "Policy accepted"}
		if _, err := parsePolicy(p); err != nil {
			accepted.Status, accepted.Reason, accepted.Message = metav1.ConditionFalse, "Invalid", err.Error()
		}
		if !meta.SetStatusCondition(&current.Conditions, accepted) && current.ObservedGeneration == p.GetGeneration() {
			continue
		}
		current.ObservedGeneration = p.GetGeneration()
		p.Object["status"], err = runtime.DefaultUnstructuredConverter.ToUnstructured(&current)
		if err == nil {
			_, err = o.Client.Resource(managementPolicies).Namespace(p.GetNamespace()).UpdateStatus(ctx, p, metav1.UpdateOptions{FieldManager: manager})
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Entries are alternatives. Within an entry all conditions must match, and
// each condition needs a single exact value in common.
func matchAny(entries []conjunction, facts map[string][]string) bool {
	return slices.ContainsFunc(entries, func(entry conjunction) bool {
		for _, c := range entry.All {
			if !slices.ContainsFunc(c.Values, func(v string) bool { return slices.Contains(facts[c.Attribute], v) }) {
				return false
			}
		}
		return len(entry.All) > 0
	})
}

type grants []grant

func (a *API) grantsFor(ctx context.Context, s subject) (grants, error) {
	if len(a.Identity.namespaces) == 0 || s.user == "" {
		return nil, errors.New("missing policy namespace or identity")
	}
	facts := map[string][]string{"user": {s.user}, "groups": s.groups}
	var matched grants
	// Policies can only grant. Unreachable namespaces contribute nothing.
	lists, partial := a.scopedLists(ctx, managementPolicies, a.Identity.namespaces, metav1.ListOptions{})
	a.partialGrants = partial
	if len(lists) == 0 || ctx.Err() != nil {
		return nil, errors.New("policy list unavailable")
	}
	for _, list := range lists {
		for i := range list.Items {
			p := &list.Items[i]
			status, err := statusOf(p)
			if err != nil || p.GetDeletionTimestamp() != nil || status.ObservedGeneration != p.GetGeneration() {
				continue
			}
			accepted := meta.FindStatusCondition(status.Conditions, "Accepted")
			if accepted == nil || accepted.Status != metav1.ConditionTrue || accepted.ObservedGeneration != p.GetGeneration() {
				continue
			}
			spec, err := parsePolicy(p)
			if err == nil && matchAny(spec.Principals, facts) {
				matched = append(matched, spec.Grants...)
			}
		}
	}
	return matched, nil
}

func (gs grants) permits(resource, access string, facts map[string][]string) bool {
	if !supportedLevel(resource, access) {
		return false
	}
	for _, g := range gs {
		if (g.Resource == resource || g.Resource == allResources) && (g.Access == access || g.Access == "manage") && (g.Constraints == nil || matchAny(g.Constraints, facts)) {
			return true
		}
	}
	return false
}

// Fine-grained resources never fall back to global.Admin. In particular,
// legacy traffic role bindings cannot stand in for subject-owned virtual keys.
func (a *API) managementAccess(ctx context.Context, s subject) permissionCheck {
	a.actor = s.actor
	coarse := s.coarse(a.CostManagement, !a.DisableCostWrites)
	if !a.Identity.fine {
		return coarse
	}
	// The API is copied per request. Only a resource requiring grants
	// should issue policy reads, and all rows share one decision snapshot.
	load := sync.OnceValues(func() (grants, error) { return a.grantsFor(ctx, s) })
	a.routeGrants = load
	return func(kind, verb, name string) bool {
		switch kind {
		case "traffic.route":
			if verb == "list" {
				return true
			} // object checks follow before projection
			ns, route, ok := strings.Cut(name, "/")
			gs, err := load()
			return err == nil && ok && verb == "get" && gs.permits(httpRoutes, "view", map[string][]string{
				"cluster": {a.Identity.cluster}, "namespace": {ns}, "name": {route},
			})
		case "budgets", "roles":
			return false
		default:
			return coarse != nil && coarse(kind, verb, name)
		}
	}
}
