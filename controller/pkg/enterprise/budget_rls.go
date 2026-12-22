package enterprise

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
		if value(entry, "window", "alignment") == "Calendar" || value(entry, "onBudgetExceeded") == "Degrade" {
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

var errRateLimitOwner = errors.New("RateLimitConfig is being deleted or has a different owner")

func (o BudgetStatusController) syncRateLimit(ctx context.Context, b *object, expressions map[string]string, c *metav1.Condition) error {
	valid := c.Status == metav1.ConditionTrue
	rlsCondition(b, c)
	if o.limits == nil {
		return nil
	}
	var spec fields
	if valid {
		spec = rateLimitSpec(b, expressions)
	}
	config, err := o.applyRateLimit(ctx, b, spec)
	if err != nil {
		if spec != nil {
			// An admission webhook can echo secret data. Use only the API
			// reason and code, never the untrusted body or request headers.
			c.Reason = "RateLimitConfigNotApplied"
			c.Message = rateLimitFailure(err)
		}
		return errors.New(rateLimitFailure(err))
	}
	if config != nil && c.Reason == "RateLimitConfigNotApplied" {
		o.rateLimitState(config, c)
	}
	return nil
}

func rateLimitFailure(err error) string {
	if errors.Is(err, errRateLimitOwner) {
		return errRateLimitOwner.Error()
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Code == 0 {
		return "Could not apply RateLimitConfig. Retrying."
	}
	code := status.Status().Code
	return conditionText(fmt.Sprintf("RateLimitConfig write failed: %s (HTTP %d). Retrying.", http.StatusText(int(code)), code))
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
	if spec == nil {
		if !exists {
			return nil, nil
		}
		// No longer any usable entries. Withdraw the previous descriptors
		// without deleting the owned object or acquiring delete privileges.
		spec = fields{"raw": fields{}}
	}
	if !exists {
		desired := &object{Object: fields{"apiVersion": rateLimitConfigs.GroupVersion().String(), "kind": "RateLimitConfig", "spec": spec}}
		desired.SetName(name)
		desired.SetNamespace(ns)
		desired.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: b.GetAPIVersion(), Kind: b.GetKind(), Name: b.GetName(), UID: b.GetUID(), Controller: new(true)}})
		return client.Create(ctx, desired, metav1.CreateOptions{FieldManager: manager})
	}
	current := cached.(*object)
	if !ownedRateLimit(current, b) {
		return nil, errRateLimitOwner
	}
	if reflect.DeepEqual(current.Object["spec"], spec) {
		return current, nil
	}
	updated := current.DeepCopy()
	updated.Object["spec"] = spec
	return client.Update(ctx, updated, metav1.UpdateOptions{FieldManager: manager})
}

func ownedRateLimit(config, b *object) bool {
	owner := metav1.GetControllerOf(config)
	return owner != nil && owner.UID == b.GetUID() && owner.Kind == b.GetKind() &&
		owner.APIVersion == b.GetAPIVersion() && owner.Name == b.GetName() &&
		config.GetNamespace() == b.GetNamespace() && config.GetName() == rateLimitName(b) && config.GetDeletionTimestamp() == nil
}

func (o BudgetStatusController) rateLimitState(config *object, c *metav1.Condition) {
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
		if o.RateLimitDelivery {
			c.Status = metav1.ConditionTrue
			c.Reason = "Enforced"
			c.Message = "The rate limit service accepted the current RateLimitConfig."
			return
		}
		c.Reason = "EnforcementUnavailable"
		c.Message = "RateLimitConfig accepted. Budget delivery to the rate limit service is unavailable."
	}
}
