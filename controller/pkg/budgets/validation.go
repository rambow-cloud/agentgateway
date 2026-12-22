package budgets

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// Both xDS and status must reject the same resource, including valid siblings
// of an entry with an unknown subject key.
func Keys(raw string) sets.Set[string] {
	cfg, err := dimensions.Parse(raw)
	if err != nil {
		return nil
	}
	keys := sets.New("model", "provider", "requestedModel")
	for _, d := range slices.Concat(cfg.Hierarchy, cfg.Attributes) {
		keys.Insert(d.ID)
	}
	return keys
}

func Entries(b *unstructured.Unstructured, keys sets.Set[string]) ([]any, error) {
	items, _, _ := unstructured.NestedSlice(b.Object, "spec", "budgets")
	var problems []string
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		subject, _, err := unstructured.NestedStringMap(item, "subject")
		if err != nil {
			return nil, fmt.Errorf("invalid budget subject")
		}
		for key := range subject {
			if !keys.Has(key) {
				problems = append(problems, fmt.Sprintf("budget %q uses unknown dimension %q", item["name"], key))
			}
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return items, nil
}
