package enterprise

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

var rateLimitConfigs = schema.GroupVersionResource{Group: "ratelimit.solo.io", Version: "v1alpha1", Resource: "ratelimitconfigs"}

func rateLimitName(b *object) string {
	sum := sha256.Sum256([]byte(identityOf(b).String()))
	name := b.GetName()
	if len(name) > 43 {
		name = strings.TrimRight(name[:43], ".-")
	}
	return fmt.Sprintf("agw-budget-%s-%x", name, sum[:4])
}

// Each fixed-window entry has its own descriptor tree. An omitted descriptor
// value creates a separate counter per resolved wildcard. Keep expressions
// from the trusted dimensions ConfigMap separate from budget-supplied values.
func rateLimitSpec(b *object, expressions map[string]string) fields {
	var descriptors, limits []any
	spec, _ := b.Object["spec"].(fields)
	for _, entry := range objects(spec, "budgets") {
		if value(entry, "window", "alignment") == "Calendar" {
			continue
		}
		limit := entry["limit"].(fields)
		key := "agw_budget_" + strings.ToLower(value(limit, "unit"))
		name := value(entry, "name")
		node := fields{"key": key, "value": name}
		descriptors = append(descriptors, node)
		actions := []any{fields{"cel": fields{"key": key, "expression": strconv.Quote(name)}}}
		subject, _ := entry["subject"].(fields)
		for _, k := range slices.Sorted(maps.Keys(subject)) {
			child := fields{"key": k}
			if subject[k] != "*" {
				child["value"] = subject[k]
			}
			node["descriptors"] = []any{child}
			node = child
			actions = append(actions, fields{"cel": fields{"key": k, "expression": expressions[k]}})
		}
		node["rateLimit"] = fields{"requestsPerUnit": limit["amount"], "unit": strings.ToUpper(value(entry, "window", "unit"))}
		limits = append(limits, fields{"type": "TOKEN", "actions": actions})
	}
	if len(limits) == 0 {
		return nil
	}
	return fields{"raw": fields{"descriptors": descriptors, "rateLimits": limits}}
}

func rlsExpressions(cm *object) map[string]string {
	cfg, _ := dimensions.Parse(value(cm.Object, "data", dimensions.Key))
	expr := map[string]string{}
	for _, item := range slices.Concat(cfg.Hierarchy, cfg.Attributes) {
		expr[item.ID] = item.Expression
	}
	expr["model"] = "llm.requestModel"
	expr["provider"] = "llm.provider"
	expr["requestedModel"] = "llm.originalModel"
	return expr
}

// Never adopt an object merely because its name matches. Keep the old
// resources during a backend migration. The API server garbage collects
// them with the owning namespaced budget.
func (o BudgetStatusController) applyRateLimit(ctx context.Context, b *object, spec fields) (*object, error) {
	name := rateLimitName(b)
	ns := b.GetNamespace()
	cached, exists, err := o.limits.GetByKey(ns + "/" + name)
	if err != nil {
		return nil, err
	}
	client := o.Client.Resource(rateLimitConfigs).Namespace(ns)
	if !exists {
		desired := &object{Object: fields{"apiVersion": rateLimitConfigs.GroupVersion().String(), "kind": "RateLimitConfig", "spec": spec}}
		desired.SetName(name)
		desired.SetNamespace(ns)
		desired.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: b.GetAPIVersion(), Kind: b.GetKind(), Name: b.GetName(), UID: b.GetUID(), Controller: new(true)}})
		return client.Create(ctx, desired, metav1.CreateOptions{FieldManager: manager})
	}
	current := cached.(*object)
	owner := metav1.GetControllerOf(current)
	if owner == nil || owner.UID != b.GetUID() || owner.Kind != b.GetKind() || owner.APIVersion != b.GetAPIVersion() || owner.Name != b.GetName() || current.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("rate limit config %s/%s is unavailable or has a different owner", ns, name)
	}
	if reflect.DeepEqual(current.Object["spec"], spec) {
		return current, nil
	}
	updated := current.DeepCopy()
	updated.Object["spec"] = spec
	return client.Update(ctx, updated, metav1.UpdateOptions{FieldManager: manager})
}

func rateLimitState(config *object, c *metav1.Condition) {
	c.Status = metav1.ConditionFalse
	c.Reason = "RateLimitConfigPending"
	c.Message = "Waiting for the rate limit service to accept the current RateLimitConfig."
	status, _ := config.Object["status"].(fields)
	if status["observedGeneration"] != config.GetGeneration() {
		return
	}
	switch status["state"] {
	case "REJECTED":
		c.Reason = "RateLimitConfigRejected"
		c.Message = conditionText("The rate limit service rejected the configuration. " + value(status, "message"))
	case "ACCEPTED":
		c.Reason = "EnforcementUnavailable"
		c.Message = "RateLimitConfig accepted. Budget delivery to the rate limit service is unavailable."
	}
}
