package plugins

import (
	"cmp"
	"slices"

	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
	"istio.io/istio/pkg/ptr"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// Budget discovery can cross namespace boundaries independently of the
// namespace filter for policy targets. Only send resolved, valid entries.
func NewBudgetPlugin(c *AgwCollections) AgwPlugin {
	watch := func(resource string, filter kclient.Filter) krt.Collection[*nativeObject] {
		inf := kclient.NewDelayedInformer[*nativeObject](c.Client, nativeGV.WithResource(resource), kubetypes.DynamicInformer, filter)
		return krt.WrapClient(inf, c.KrtOpts.ToOptions("informer/budget/"+resource)...)
	}
	policies := watch("enterpriseagentgatewaypolicies", kclient.Filter{ObjectFilter: c.Client.ObjectFilter()})
	resources := watch("enterpriseagentgatewaybudgets", kclient.Filter{})
	index := krt.NewIndex(resources, "budget-namespace", func(b *nativeObject) []string { return []string{b.GetNamespace()} })
	config := krt.WrapClient(kclient.NewFiltered[*core.ConfigMap](c.Client, kclient.Filter{Namespace: c.SystemNamespace, FieldSelector: fields.OneTermEqualSelector("metadata.name", dimensions.Name).String()}), c.KrtOpts.ToOptions("informer/BudgetDimensions")...)
	build := func(input PolicyPluginInput) (krt.StatusCollection[controllers.Object, any], krt.Collection[AgwPolicy]) {
		return nil, krt.NewManyCollection(policies, func(ctx krt.HandlerContext, raw *nativeObject) []AgwPolicy {
			if raw.GetDeletionTimestamp() != nil {
				return nil
			}
			spec, _, _ := unstructured.NestedMap(raw.Object, "spec")
			traffic, ok := spec["traffic"].(map[string]any)
			if !ok {
				return nil
			}
			projected := map[string]any{}
			for _, key := range []string{"targetRefs", "targetSelectors", "strategy"} {
				if v, ok := spec[key]; ok {
					projected[key] = v
				}
			}
			p := projectedPolicy(raw, projected)
			if p == nil {
				return nil
			}
			for _, ref := range p.Spec.TargetRefs {
				if ref.Group != "gateway.networking.k8s.io" || (ref.Kind != "Gateway" && ref.Kind != "HTTPRoute") {
					return nil
				}
			}
			for _, ref := range p.Spec.TargetSelectors {
				if ref.Group != "gateway.networking.k8s.io" || (ref.Kind != "Gateway" && ref.Kind != "HTTPRoute") {
					return nil
				}
			}

			cfg, enabled := traffic["entBudgetEnforcement"].(map[string]any)
			var keys sets.Set[string]
			if enabled {
				cm := ptr.Flatten(krt.FetchOne(ctx, config, krt.FilterKey(c.SystemNamespace+"/"+dimensions.Name)))
				keys = budgetKeys(cm)
			}
			// A missing or unparsable dimensions ConfigMap fails open, even
			// for built-ins. This differs from a valid selector matching no budgets.
			snapshot := &api.BudgetEnforcement{Disabled: keys == nil}
			if !snapshot.Disabled {
				snapshot.BlockUnmatched = cfg["onNoMatchingBudget"] == "Block"
				var all []*core.Namespace
				if from, _, _ := unstructured.NestedString(cfg, "discovery", "namespaces", "from"); from == "All" || from == "Selector" {
					all = krt.Fetch(ctx, c.Namespaces)
				}
				namespaces, err := budgets.Namespaces(p.Namespace, cfg, all)
				if err != nil {
					return nil
				}
				for _, ns := range sets.List(namespaces) {
					for _, b := range index.Fetch(ctx, ns) {
						snapshot.Entries = append(snapshot.Entries, budgetEntries(b, keys)...)
					}
				}
				slices.SortFunc(snapshot.Entries, func(a, b *api.BudgetEnforcement_Entry) int { return cmp.Compare(a.Name, b.Name) })
			}
			id := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
			base := &api.Policy{
				Key: "enterprise/budget/" + id.String(), Name: TypedResourceFromName(nativePolicyKind, id),
				Inheritance: translatePolicyInheritance(p.Spec.Strategy), CreationTimestamp: max(0, p.CreationTimestamp.Unix()),
				Kind: &api.Policy_Traffic{Traffic: &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_BudgetEnforcement{BudgetEnforcement: snapshot}}},
			}
			_, out := attachPolicy(ctx, p, c, input.References, []*api.Policy{base}, nil, true)
			return out
		}, c.KrtOpts.ToOptions("policies/BudgetEnforcement")...)
	}
	return AgwPlugin{ContributesPolicies: map[schema.GroupKind]PolicyPlugin{nativeGV.WithKind("EnterpriseAgentgatewayBudget").GroupKind(): {Build: build}}}
}

func budgetKeys(cm *core.ConfigMap) sets.Set[string] {
	if cm == nil || cm.DeletionTimestamp != nil {
		return nil
	}
	cfg, err := dimensions.Parse(cm.Data[dimensions.Key])
	if err != nil {
		return nil
	}
	keys := sets.New("model", "provider", "requestedModel")
	for _, d := range slices.Concat(cfg.Hierarchy, cfg.Attributes) {
		keys.Insert(d.ID)
	}
	return keys
}

// A single unknown dimension invalidates the entire budget, not its siblings
// discovered by the same policy. Input types and limits are validated by the CRD.
func budgetEntries(b *nativeObject, keys sets.Set[string]) []*api.BudgetEnforcement_Entry {
	if b.GetDeletionTimestamp() != nil {
		return nil
	}
	items, _, _ := unstructured.NestedSlice(b.Object, "spec", "budgets")
	var out []*api.BudgetEnforcement_Entry
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		subject, _, err := unstructured.NestedStringMap(item, "subject")
		if err != nil {
			return nil
		}
		for key := range subject {
			if !keys.Has(key) {
				return nil
			}
		}
		str := func(path ...string) string { v, _, _ := unstructured.NestedString(item, path...); return v }
		amount, _, _ := unstructured.NestedInt64(item, "limit", "amount")
		entry := &api.BudgetEnforcement_Entry{
			Name: b.GetNamespace() + "/" + b.GetName() + "/" + str("name"), Subject: subject, BlockUnresolved: str("onUnresolvedSubject") == "Block",
			Amount: amount, LimitUnit: str("limit", "unit"), WindowUnit: str("window", "unit"),
			Alignment: cmp.Or(str("window", "alignment"), "Fixed"), OnExceeded: str("onBudgetExceeded"),
		}
		if tz := str("window", "timeZone"); tz != "" {
			entry.TimeZone = &tz
		}
		out = append(out, entry)
	}
	return out
}
