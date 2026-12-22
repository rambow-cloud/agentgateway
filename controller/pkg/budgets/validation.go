package budgets

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// Dimensions maps declared dimension IDs to syntax validity.
type Dimensions map[string]bool

type Problem struct{ Reason, Message string }

// Both xDS and status must reject the same resource, including valid siblings
// of an entry with an unknown subject key.
func Keys(raw string) Dimensions {
	cfg, err := dimensions.Parse(raw)
	if err != nil {
		return nil
	}
	invalid, err := cfg.InvalidExpressions()
	if err != nil {
		return nil
	}
	keys := Dimensions{"model": true, "provider": true, "requestedModel": true}
	for _, d := range slices.Concat(cfg.Hierarchy, cfg.Attributes) {
		keys[d.ID] = true
	}
	for _, id := range invalid {
		keys[id] = false
	}
	return keys
}

func Entries(b *unstructured.Unstructured, keys Dimensions) ([]any, *Problem) {
	items, _, _ := unstructured.NestedSlice(b.Object, "spec", "budgets")
	reason := "EnforcementUnavailable"
	var problems []string
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		subject, _, err := unstructured.NestedStringMap(item, "subject")
		if err != nil {
			return nil, &Problem{reason, "invalid budget subject"}
		}
		for key := range subject {
			if valid, known := keys[key]; !known {
				problems = append(problems, fmt.Sprintf("budget %q uses unknown dimension %q", item["name"], key))
			} else if !valid {
				reason = "InvalidDimensionExpression"
				problems = append(problems, fmt.Sprintf("Budget entry %q dimension %q: invalid CEL syntax.", item["name"], key))
			}
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return nil, &Problem{reason, strings.Join(problems, "; ")}
	}
	return items, nil
}
