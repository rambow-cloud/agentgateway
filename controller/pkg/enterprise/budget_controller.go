package enterprise

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/dynamicinformer"
)

const budgetController = "agentgateway.dev/budget-controller"

var namespaceResource = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
var gatewayClasses = inventory["traffic.gateway"].GroupVersion().WithResource("gatewayclasses")

// RunBudgetController has its own service account. In particular, neither UI
// visibility nor permissions on API key Secrets affect namespace discovery.
func (o Operator) RunBudgetController(ctx context.Context) error {
	f := dynamicinformer.NewDynamicSharedInformerFactory(o.Client, 0)
	sources := []schema.GroupVersionResource{namespaceResource, gatewayClasses, inventory["traffic.gateway"], inventory["traffic.route"], enterprisePolicies, enterpriseBudgets}
	read := func(gvr schema.GroupVersionResource) []*object {
		items := f.ForResource(gvr).Informer().GetStore().List()
		result := make([]*object, len(items))
		for i, item := range items {
			result[i] = item.(*object)
		}
		return result
	}
	return watchResources(ctx, f, "budgets", func(ctx context.Context) error {
		input := budgetInputs{namespaces: read(namespaceResource), classes: read(gatewayClasses), gateways: read(inventory["traffic.gateway"]), routes: read(inventory["traffic.route"]), policies: read(enterprisePolicies), budgets: read(enterpriseBudgets)}
		index := input.build()
		var failures []error
		for _, policy := range input.policies {
			if policy.GetDeletionTimestamp() != nil {
				continue
			}
			next := attachmentStatus(policy, index.policies[identityOf(policy)])
			if next == nil {
				continue
			}
			// The cached resourceVersion protects a concurrent update or recreation.
			_, err := o.Client.Resource(enterprisePolicies).Namespace(policy.GetNamespace()).UpdateStatus(ctx, next, metav1.UpdateOptions{})
			if err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}, sources...)
}

// Only report attachment here. Budget Enforced requires data-plane confirmation.
func attachmentStatus(policy *object, entry *enforcement) *object {
	status, _ := policy.Object["status"].(fields)
	existing := objects(status, "ancestors")
	next := make([]any, 0, 16)
	previous := map[types.NamespacedName]fields{}
	for _, item := range existing {
		if item["controllerName"] != budgetController {
			next = append(next, item)
			continue
		}
		ref, _ := item["ancestorRef"].(fields)
		previous[types.NamespacedName{Namespace: value(ref, "namespace"), Name: value(ref, "name")}] = item
	}
	if entry == nil && len(previous) == 0 {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	add := func(id types.NamespacedName, group, attached, reason, message string) {
		ref := fields{"group": group, "kind": "Gateway", "name": id.Name}
		if id.Namespace != "" {
			ref["namespace"] = id.Namespace
		}
		condition := func(kind, state, why, msg string) fields {
			transition := now
			for _, c := range objects(previous[id], "conditions") {
				if c["type"] == kind && c["status"] == state {
					transition = value(c, "lastTransitionTime")
				}
			}
			return fields{"type": kind, "status": state, "reason": why, "message": msg, "observedGeneration": policy.GetGeneration(), "lastTransitionTime": transition}
		}
		next = append(next, fields{"ancestorRef": ref, "controllerName": budgetController, "conditions": []any{
			condition("Accepted", "True", "Valid", "Policy accepted"),
			condition("Attached", attached, reason, message),
		}})
	}
	if entry != nil {
		parents := entry.gateways.UnsortedList()
		slices.SortFunc(parents, func(a, b types.NamespacedName) int { return strings.Compare(a.String(), b.String()) })
		// Gateway API limits the entire list, including other controllers, to 16.
		problems := entry.problems
		if len(next)+len(parents) > 16 {
			problems = append(slices.Clone(problems), "ancestor status limit reached")
		}
		if len(problems) > 0 && len(next) < 16 {
			add(types.NamespacedName{Name: "StatusSummary"}, "agentgateway.dev", "False", "Pending", strings.Join(problems, "; "))
		}
		for _, parent := range parents {
			if len(next) >= 16 {
				break
			}
			add(parent, gatewayGroup, "True", "Attached", "Attached to all targets")
		}
	}
	if reflect.DeepEqual(status["ancestors"], next) {
		return nil
	}
	result := policy.DeepCopy()
	if result.Object["status"] == nil {
		result.Object["status"] = fields{}
	}
	result.Object["status"].(fields)["ancestors"] = next
	return result
}
