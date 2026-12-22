package enterprise

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	budgetconfig "github.com/agentgateway/agentgateway/controller/pkg/budgets"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func (o BudgetStatusController) syncBudgets(ctx context.Context, resources []*object, index budgetIndex, cm *object) error {
	var keys budgetconfig.Dimensions
	var expressions map[string]string
	missing := cm == nil || cm.GetDeletionTimestamp() != nil
	if !missing {
		keys = budgetconfig.Keys(value(cm.Object, "data", dimensions.Key))
		if o.limits != nil && keys != nil {
			expressions = rlsExpressions(cm)
		}
	}
	selected := map[types.NamespacedName][]types.NamespacedName{}
	for id, p := range index.policies {
		for b := range p.budgets {
			selected[b] = append(selected[b], id)
		}
	}
	warnings := map[types.NamespacedName][]string{}
	var failures []error
	for _, b := range resources {
		if b.GetDeletionTimestamp() != nil {
			continue
		}
		refs := selected[identityOf(b)]
		accepted, enforced := budgetConditions(b, len(refs) > 0, missing, keys)
		if o.RLS && len(refs) > 0 {
			delivery := o
			for _, id := range refs {
				if index.policies[id].rlsUnavailable {
					delivery.RateLimitDelivery = false
					break
				}
			}
			if err := delivery.syncRateLimit(ctx, b, expressions, &enforced); err != nil {
				failures = append(failures, err)
			}
		}
		if enforced.Status == metav1.ConditionFalse {
			for _, id := range refs {
				msg := enforced.Message
				if id.Namespace != b.GetNamespace() {
					msg = "A discovered budget in another namespace cannot be enforced."
				}
				warnings[id] = append(warnings[id], msg)
			}
		}
		if err := o.updateBudgetStatus(ctx, b, accepted, enforced); err != nil {
			failures = append(failures, err)
		}
	}
	for id, messages := range warnings {
		slices.Sort(messages)
		index.policies[id].warning = conditionText(strings.Join(slices.Compact(messages), "; "))
	}
	return errors.Join(failures...)
}

// Enforced describes configuration, independently of each proxy's connection.
func budgetConditions(b *object, selected, missing bool, keys budgetconfig.Dimensions) (metav1.Condition, metav1.Condition) {
	accepted := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Valid", Message: "Budget is valid.", ObservedGeneration: b.GetGeneration()}
	spec, _ := b.Object["spec"].(fields)
	var warnings []string
	for _, entry := range objects(spec, "budgets") {
		zone := value(entry, "window", "timeZone")
		if zone != "" {
			if _, err := time.LoadLocation(zone); err != nil {
				warnings = append(warnings, fmt.Sprintf("budget %q window timeZone %q is unknown (UTC is used)", value(entry, "name"), zone))
			}
		}
	}
	if len(warnings) > 0 {
		accepted.Reason = "PartiallyValid"
		accepted.Message = conditionText(strings.Join(warnings, "; "))
	}
	enforced := metav1.Condition{Type: "Enforced", Status: metav1.ConditionFalse, ObservedGeneration: b.GetGeneration()}
	switch {
	case !selected:
		enforced.Reason = "NotReferenced"
		enforced.Message = "Budget is not selected by an EnterpriseAgentgatewayPolicy with budget enforcement enabled."
	case missing:
		enforced.Reason = "DimensionsConfigNotFound"
		enforced.Message = "The budget dimensions ConfigMap was not found."
	case keys == nil:
		enforced.Reason = "DimensionsConfigInvalid"
		enforced.Message = "The budget dimensions ConfigMap could not be parsed."
	default:
		if _, problem := budgetconfig.Entries(b, keys); problem != nil {
			enforced.Reason = problem.Reason
			enforced.Message = conditionText(problem.Message)
		} else {
			enforced.Status = metav1.ConditionTrue
			enforced.Reason = "Enforced"
			enforced.Message = "Budget is configured for enforcement against the budget database."
		}
	}
	return accepted, enforced
}

func (o BudgetStatusController) updateBudgetStatus(ctx context.Context, b *object, accepted, enforced metav1.Condition) error {
	current, err := statusOf(b)
	if err != nil {
		return err
	}
	changed := meta.SetStatusCondition(&current.Conditions, accepted)
	changed = meta.SetStatusCondition(&current.Conditions, enforced) || changed
	if o.RLS && enforced.Reason != "NotReferenced" {
		deprecated := metav1.Condition{Type: "BackendDeprecated", Status: metav1.ConditionTrue, Reason: "RLSBudgetBackend", ObservedGeneration: b.GetGeneration(), Message: "The rls budget backend is deprecated. Migrate to postgres."}
		changed = meta.SetStatusCondition(&current.Conditions, deprecated) || changed
	} else {
		changed = meta.RemoveStatusCondition(&current.Conditions, "BackendDeprecated") || changed
	}
	if !changed {
		return nil
	}
	status, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&current)
	if err != nil {
		return err
	}
	next := b.DeepCopy()
	next.Object["status"] = fields{"conditions": status["conditions"]}
	_, err = o.Client.Resource(enterpriseBudgets).Namespace(b.GetNamespace()).UpdateStatus(ctx, next, metav1.UpdateOptions{FieldManager: manager})
	return err
}

// A valid budget definition by itself does not confirm RLS enforcement.
func rlsCondition(b *object, c *metav1.Condition) {
	spec, _ := b.Object["spec"].(fields)
	calendar, degrade := false, false
	for _, entry := range objects(spec, "budgets") {
		if value(entry, "onUnresolvedSubject") == "Block" {
			c.Status = metav1.ConditionFalse
			c.Reason = "UnsupportedUnresolvedSubjectAction"
			c.Message = "onUnresolvedSubject: Block requires the postgres budget backend"
			return
		}
		calendar = calendar || value(entry, "window", "alignment") == "Calendar"
		degrade = degrade || value(entry, "onBudgetExceeded") == "Degrade"
	}
	if c.Reason == "InvalidDimensionExpression" {
		c.Reason = "EnforcementUnavailable"
	}
	if c.Status != metav1.ConditionTrue {
		return
	}
	c.Status = metav1.ConditionFalse
	if calendar {
		c.Reason = "EnforcementUnavailable"
		c.Message = "calendar-aligned windows are not supported by the rls budget backend; they require the postgres budget backend"
		return
	}
	if degrade {
		c.Reason = "EnforcementUnavailable"
		c.Message = "onBudgetExceeded: Degrade requires the postgres budget backend"
		return
	}
	c.Reason = "RateLimitConfigNotApplied"
	c.Message = "No generated RateLimitConfig has been applied for this budget."
}
