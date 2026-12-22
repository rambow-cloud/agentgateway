// Package budgets shares native budget discovery across status and xDS translation.
package budgets

import (
	"fmt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
)

func Namespaces[T metav1.Object](ns string, config map[string]any, namespaces []T) (sets.Set[string], error) {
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
		data, ok := raw["selector"].(map[string]any)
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
