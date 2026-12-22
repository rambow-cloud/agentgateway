package enterprise

import (
	"context"
	"net/http"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
)

// A name and subject do not exist yet. Only project namespace constraints
// here. writeBudget checks the complete grant on every proposed entry.
func (b budgetAccess) candidateNamespace(ns string) bool {
	if !b.fine {
		_, _, manage := b.entry(ns, "", nil)
		return manage
	}
	return b.writes && slices.ContainsFunc(b.grants, func(g grant) bool {
		if g.Access != "manage" || (g.Resource != budgets && g.Resource != allResources) {
			return false
		}
		return g.Constraints == nil || slices.ContainsFunc(g.Constraints, func(c conjunction) bool {
			return !slices.ContainsFunc(c.All, func(q condition) bool {
				return q.Attribute == "namespace" && !slices.Contains(q.Values, ns)
			})
		})
	})
}

func attachedBudgetPolicy(p *object) bool {
	status, _ := p.Object["status"].(fields)
	for _, ancestor := range objects(status, "ancestors") {
		ref, _ := ancestor["ancestorRef"].(fields)
		if ancestor["controllerName"] != budgetController || ref["group"] != gatewayGroup || ref["kind"] != "Gateway" {
			continue
		}
		if observed(ancestor, p.GetGeneration())["Attached"] == "True" {
			return true
		}
	}
	return false
}

func (a *API) budgetNamespaceOptions(ctx context.Context, w http.ResponseWriter) {
	if a.Identity == nil || !a.CostManagement || a.DisableCostWrites || a.caller.user == "" {
		http.Error(w, "Resource unavailable", http.StatusForbidden)
		return
	}
	unavailable := func() { http.Error(w, "Could not check budget discovery", http.StatusServiceUnavailable) }
	access, err := a.budgetAccess(ctx)
	if err != nil {
		unavailable()
		return
	}
	scope := a.Identity.namespaces
	cli := a.Client.Resource(namespaceResource)
	var candidates []*object
	include := func(o *object) {
		if o.GetDeletionTimestamp() == nil && access.candidateNamespace(o.GetName()) {
			candidates = append(candidates, o)
		}
	}
	partial := a.partialGrants
	if slices.Contains(scope, metav1.NamespaceAll) {
		list, err := cli.List(ctx, metav1.ListOptions{})
		if err != nil {
			unavailable()
			return
		}
		for i := range list.Items {
			include(&list.Items[i])
		}
	} else {
		for _, ns := range scope {
			if !access.candidateNamespace(ns) {
				continue
			}
			item, err := cli.Get(ctx, ns, metav1.GetOptions{})
			if err != nil {
				partial = partial || !apierrors.IsNotFound(err)
				continue
			}
			include(item)
		}
	}
	covered := sets.New[string]()
	if len(candidates) > 0 {
		lists, failed := a.scopedLists(ctx, enterprisePolicies, scope, metav1.ListOptions{})
		if len(lists) == 0 || ctx.Err() != nil {
			unavailable()
			return
		}
		partial = partial || failed
		for _, list := range lists {
			for i := range list.Items {
				p := &list.Items[i]
				config, found, err := unstructured.NestedMap(p.Object, "spec", "traffic", "entBudgetEnforcement")
				if err != nil || !found || p.GetDeletionTimestamp() != nil || !attachedBudgetPolicy(p) {
					continue
				}
				matched, err := budgetNamespaces(p.GetNamespace(), config, candidates)
				if err == nil {
					covered.Insert(matched.UnsortedList()...)
				}
			}
		}
	}
	options := make([]fields, 0, len(candidates))
	for _, o := range candidates {
		options = append(options, fields{"name": o.GetName(), "covered": covered.Has(o.GetName())})
	}
	respond(w, fields{"cluster": a.Identity.cluster, "namespaces": options, "partial": partial})
}
