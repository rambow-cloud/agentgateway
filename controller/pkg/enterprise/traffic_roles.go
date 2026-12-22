package enterprise

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfields "k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// RunRoleController observes cluster-scoped traffic bindings, never the
// namespaced access records that contain legacy API key digests.
func (o Operator) RunRoleController(ctx context.Context) error {
	if len(validation.IsDNS1123Label(o.Namespace)) != 0 {
		return errors.New("invalid dimensions namespace")
	}
	bindings := dynamicinformer.NewDynamicSharedInformerFactory(o.Client, 0).ForResource(trafficBindings).Informer()
	config := dynamicinformer.NewFilteredDynamicSharedInformerFactory(o.Client, 0, o.Namespace, func(options *metav1.ListOptions) {
		options.FieldSelector = kfields.OneTermEqualSelector("metadata.name", dimensions.Name).String()
	}).ForResource(configMaps).Informer()
	return watchInformers(ctx, "traffic-roles", func(ctx context.Context) error {
		item, _, err := config.GetStore().GetByKey(o.Namespace + "/" + dimensions.Name)
		if err != nil {
			return err
		}
		cm, _ := item.(*object)
		ids := roleDimensions(cm)
		var failures []error
		for _, item := range bindings.GetStore().List() {
			binding := item.(*object)
			if binding.GetDeletionTimestamp() != nil {
				continue
			}
			if err := o.syncTrafficRole(ctx, binding, ids); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}, bindings, config)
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
		message := strings.Join(problems, "; ")
		if len(message) > 32768 {
			message = strings.ToValidUTF8(message[:32765], "") + "..."
		}
		c.Message = message
	}
	return c
}
