package enterprise

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

const budgetController = "agentgateway.dev/budget-controller"

var namespaceResource = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
var gatewayClasses = inventory["traffic.gateway"].GroupVersion().WithResource("gatewayclasses")

// RunBudgetController has its own service account. In particular, neither UI
// visibility nor permissions on API key Secrets affect namespace discovery.
func (o Operator) RunBudgetController(ctx context.Context) error {
	return (BudgetStatusController{Operator: o}).watch(ctx, false)
}

// BudgetStatusController runs on the elected control-plane leader. Namespace
// discovery for budgets is independent of the filter applied to policy targets.
type BudgetStatusController struct {
	Operator
	ControllerName    string
	Filter            func(any) bool
	RLS               bool
	RateLimitAPI      bool
	RateLimitDelivery bool
	Extensions        *ExtensionController
	limits            cache.Store
}

func (o BudgetStatusController) Start(ctx context.Context) error { return o.watch(ctx, true) }

func (o BudgetStatusController) watch(ctx context.Context, writeBudgetStatus bool) error {
	f := dynamicinformer.NewDynamicSharedInformerFactory(o.Client, 0)
	sources := []schema.GroupVersionResource{namespaceResource, gatewayClasses, inventory["traffic.gateway"], inventory["traffic.route"], enterprisePolicies, enterpriseBudgets}
	var informers []cache.SharedIndexInformer
	for _, source := range sources {
		informers = append(informers, f.ForResource(source).Informer())
	}
	if o.RLS && o.RateLimitAPI {
		limits := f.ForResource(rateLimitConfigs).Informer()
		o.limits = limits.GetStore()
		informers = append(informers, limits)
	}
	var config cache.SharedIndexInformer
	if writeBudgetStatus {
		config = o.dimensionsInformer()
		informers = append(informers, config)
	}
	read := func(gvr schema.GroupVersionResource) []*object {
		items := f.ForResource(gvr).Informer().GetStore().List()
		result := make([]*object, 0, len(items))
		for _, item := range items {
			switch gvr {
			case enterprisePolicies, inventory["traffic.gateway"], inventory["traffic.route"]:
				if o.Filter != nil && !o.Filter(item) {
					continue
				}
			}
			result = append(result, item.(*object))
		}
		return result
	}
	return watchInformers(ctx, "budgets", func(ctx context.Context) error {
		input := budgetInputs{controllerName: o.ControllerName, namespaces: read(namespaceResource), classes: read(gatewayClasses), gateways: read(inventory["traffic.gateway"]), routes: read(inventory["traffic.route"]), policies: read(enterprisePolicies), budgets: read(enterpriseBudgets)}
		index := input.build()
		if o.RLS && o.Extensions != nil {
			o.Extensions.markUnavailable(input, index)
		}
		var failures []error
		if writeBudgetStatus {
			item, _, err := config.GetStore().GetByKey(o.Namespace + "/" + dimensions.Name)
			if err != nil {
				return err
			}
			cm, _ := item.(*object)
			if err := o.syncBudgets(ctx, input.budgets, index, cm); err != nil {
				failures = append(failures, err)
			}
		}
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
	}, informers...)
}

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
	add := func(id types.NamespacedName, group string, problems []string, ignored int) {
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
		var conditions []any
		if group == gatewayGroup || len(problems) > 0 {
			attached := condition("Attached", "True", "Attached", "Attached to all targets")
			if len(problems) > 0 {
				attached = condition("Attached", "False", "Pending", strings.Join(problems, "; "))
			}
			accepted := condition("Accepted", "True", "Valid", "Policy accepted")
			if entry.warning != "" {
				accepted = condition("Accepted", "True", "PartiallyValid", entry.warning)
			}
			conditions = []any{accepted, attached}
		}
		if ignored > 0 {
			conditions = append(conditions, condition("StatusSummarized", "True", "StatusSummary", fmt.Sprintf("%d AncestorRefs ignored due to max status size", ignored)))
		}
		next = append(next, fields{"ancestorRef": ref, "controllerName": budgetController, "conditions": conditions})
	}
	if entry != nil && len(next) < 16 {
		parents := entry.gateways.UnsortedList()
		slices.SortFunc(parents, func(a, b types.NamespacedName) int { return strings.Compare(a.String(), b.String()) })
		// Reserve one shared summary for unresolved targets or truncation.
		slots := 16 - len(next)
		summary := len(entry.problems) > 0 || len(parents) > slots
		if summary {
			slots--
		}
		for _, parent := range parents[:min(slots, len(parents))] {
			add(parent, gatewayGroup, nil, 0)
		}
		if summary {
			add(types.NamespacedName{Name: "StatusSummary"}, "agentgateway.dev", entry.problems, max(0, len(parents)-slots))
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
