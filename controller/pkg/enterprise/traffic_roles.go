package enterprise

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kfields "k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// RunRoleController observes cluster-scoped traffic bindings, never the
// namespaced access records that contain legacy API key digests.
func (o Operator) RunRoleController(ctx context.Context) error {
	if len(validation.IsDNS1123Label(o.Namespace)) != 0 {
		return errors.New("invalid dimensions namespace")
	}
	cluster := dynamicinformer.NewDynamicSharedInformerFactory(o.Client, 0)
	bindings := cluster.ForResource(trafficBindings).Informer()
	policies := cluster.ForResource(enterprisePolicies).Informer()
	config := o.dimensionsInformer()
	return watchInformers(ctx, "traffic-roles", func(ctx context.Context) error {
		item, _, err := config.GetStore().GetByKey(o.Namespace + "/" + dimensions.Name)
		if err != nil {
			return err
		}
		cm, _ := item.(*object)
		ids := roleDimensions(cm)
		var failures []error
		bound := sets.New[string]()
		for _, item := range bindings.GetStore().List() {
			binding := item.(*object)
			if binding.GetDeletionTimestamp() != nil {
				continue
			}
			// AuthorizationValid checks role names, even on rejected bindings.
			roles, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "roles")
			bound.Insert(roles...)
			if err := o.syncTrafficRole(ctx, binding, ids); err != nil {
				failures = append(failures, err)
			}
		}
		for _, item := range policies.GetStore().List() {
			next := roleReferenceStatus(item.(*object), bound)
			if next == nil {
				continue
			}
			_, err := o.Client.Resource(enterprisePolicies).Namespace(next.GetNamespace()).UpdateStatus(ctx, next, metav1.UpdateOptions{FieldManager: manager})
			if err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}, bindings, config, policies)
}

func (o Operator) dimensionsInformer() cache.SharedIndexInformer {
	return dynamicinformer.NewFilteredDynamicSharedInformerFactory(o.Client, 0, o.Namespace, func(options *metav1.ListOptions) {
		options.FieldSelector = kfields.OneTermEqualSelector("metadata.name", dimensions.Name).String()
	}).ForResource(configMaps).Informer()
}

func roleDimensions(cm *object) sets.Set[string] {
	if cm == nil || cm.GetDeletionTimestamp() != nil {
		return nil
	}
	cfg, err := dimensions.Parse(value(cm.Object, "data", dimensions.Key))
	if err != nil {
		return nil
	}
	if _, err = cfg.Expressions(); err != nil {
		return nil
	}
	return dimensionIDs(cfg)
}

func (o Operator) syncTrafficRole(ctx context.Context, binding *object, ids sets.Set[string]) error {
	current, err := statusOf(binding)
	if err != nil {
		return err
	}
	condition := roleAcceptance(binding, ids)
	if !meta.SetStatusCondition(&current.Conditions, condition) {
		return nil
	}
	status, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&current)
	if err != nil {
		return err
	}
	// This CRD tracks observedGeneration on each condition only.
	next := binding.DeepCopy()
	next.Object["status"] = fields{"conditions": status["conditions"]}
	_, err = o.Client.Resource(trafficBindings).UpdateStatus(ctx, next, metav1.UpdateOptions{FieldManager: manager})
	return err
}

func roleAcceptance(binding *object, ids sets.Set[string]) metav1.Condition {
	c := metav1.Condition{Type: "Accepted", ObservedGeneration: binding.GetGeneration(), Status: metav1.ConditionFalse}
	if ids == nil {
		c.Reason, c.Message = "DimensionsConfigInvalid", "Cannot load the dimensions ConfigMap"
		return c
	}
	spec, _ := binding.Object["spec"].(fields)
	subjects := objects(spec, "subjects")
	valid := 0
	invalid := false
	var problems []string
	for i, subject := range subjects {
		dims, _ := subject["dimensions"].(fields)
		var unknown, empty []string
		for name, raw := range dims {
			if !ids.Has(name) {
				unknown = append(unknown, name)
			}
			if list, _ := raw.([]any); len(list) == 0 {
				empty = append(empty, name)
			}
		}
		if len(dims) == 0 {
			invalid = true
			problems = append(problems, fmt.Sprintf("subjects[%d] has no dimensions", i))
		} else if len(empty) > 0 {
			invalid = true
			slices.Sort(empty)
			problems = append(problems, fmt.Sprintf("subjects[%d] has empty value lists for dimensions: %s", i, strings.Join(empty, ", ")))
		} else if len(unknown) > 0 {
			slices.Sort(unknown)
			problems = append(problems, fmt.Sprintf("subjects[%d] names unknown dimensions: %s", i, strings.Join(unknown, ", ")))
		} else {
			valid++
		}
	}
	if valid > 0 {
		c.Status = metav1.ConditionTrue
	}
	switch {
	case len(subjects) == 0:
		c.Reason, c.Message = "InvalidSubject", "Binding has no subjects"
	case valid == len(subjects):
		c.Reason, c.Message = "Valid", "All subjects are valid"
	case valid > 0:
		c.Reason = "PartiallyValid"
	case invalid:
		c.Reason = "InvalidSubject"
	default:
		c.Reason = "UnknownDimension"
	}
	if len(problems) > 0 {
		c.Message = conditionText(strings.Join(problems, "; "))
	}
	return c
}

func conditionText(s string) string {
	if len(s) > 32768 {
		return strings.ToValidUTF8(s[:32765], "") + "..."
	}
	return s
}

// Report explicit references only. The controller does not infer grants from
// arbitrary CEL, publish caller identities, or claim a Gateway attachment.
func roleReferenceStatus(policy *object, bound sets.Set[string]) *object {
	if policy.GetDeletionTimestamp() != nil {
		return nil
	}
	required := sets.New[string]()
	for _, path := range [][]string{{"spec", "traffic", "authorization"}, {"spec", "backend", "authorization"}, {"spec", "backend", "mcp", "authorization"}} {
		roles, _, _ := unstructured.NestedStringSlice(policy.Object, append(path, "roles", "anyOf")...)
		required.Insert(roles...)
	}
	const owner = "agentgateway.dev/role-controller"
	status, _ := policy.Object["status"].(fields)
	parents, _ := status["ancestors"].([]any)
	index := slices.IndexFunc(parents, func(v any) bool { m, _ := v.(fields); return m["controllerName"] == owner })
	if index < 0 && (len(required) == 0 || len(parents) >= 16) {
		return nil
	}
	parents = slices.Clone(parents)
	if len(required) == 0 {
		parents = slices.Delete(parents, index, index+1)
	} else {
		condition := metav1.Condition{Type: "AuthorizationValid", Reason: "Valid", Message: "All referenced roles are bound", Status: metav1.ConditionTrue, ObservedGeneration: policy.GetGeneration()}
		if missing := sets.List(required.Difference(bound)); len(missing) > 0 {
			condition.Status, condition.Reason = metav1.ConditionFalse, "RoleNotBound"
			condition.Message = conditionText("No role bindings grant roles: " + strings.Join(missing, ", "))
		}
		var previous policyStatus
		if index >= 0 {
			parent := parents[index].(fields)
			_ = runtime.DefaultUnstructuredConverter.FromUnstructured(parent, &previous)
		}
		if !meta.SetStatusCondition(&previous.Conditions, condition) {
			return nil
		}
		encoded, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&previous)
		entry := fields{"ancestorRef": fields{"group": "agentgateway.dev", "kind": "Gateway", "name": "StatusSummary"}, "controllerName": owner, "conditions": encoded["conditions"]}
		if index < 0 {
			parents = append(parents, entry)
		} else {
			parents[index] = entry
		}
	}
	next := policy.DeepCopy()
	_ = unstructured.SetNestedSlice(next.Object, parents, "status", "ancestors")
	return next
}
