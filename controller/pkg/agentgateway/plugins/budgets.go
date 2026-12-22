package plugins

import (
	"cmp"
	"crypto/sha256"
	"fmt"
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
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
	"github.com/agentgateway/agentgateway/controller/pkg/utils/kubeutils"
)

// Keep only public service details
// and budget UIDs in the shared policy collections.
type BudgetRLS struct {
	resolve func(krt.HandlerContext, types.NamespacedName) *BudgetRLS
	service *api.BudgetEnforcement_RateLimitService
	sign    func(string) string
}

func NewBudgetRLS(namespace string, port uint16, ca, key []byte) *BudgetRLS {
	return &BudgetRLS{
		service: &api.BudgetEnforcement_RateLimitService{Address: fmt.Sprintf("https://rate-limiter.%s.svc:%d", namespace, port), CaCert: ca},
		sign:    func(uid string) string { return rls.Domain(key, uid) },
	}
}

// Budget discovery can cross namespace boundaries independently of the
// namespace filter for policy targets. Only send resolved, valid entries.
func NewBudgetPlugin(c *AgwCollections, credentials kubeutils.CredentialResolver) AgwPlugin {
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
			if auth, ok := traffic["apiKeyAuthentication"]; ok {
				projected["traffic"] = map[string]any{"apiKeyAuthentication": auth, "phase": traffic["phase"]}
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
			var keys budgets.Dimensions
			if enabled {
				cm := ptr.Flatten(krt.FetchOne(ctx, config, krt.FilterKey(c.SystemNamespace+"/"+dimensions.Name)))
				keys = budgetKeys(cm)
			}
			// A missing or unparsable dimensions ConfigMap fails open, even
			// for built-ins. This differs from a valid selector matching no budgets.
			snapshot := &api.BudgetEnforcement{Disabled: keys == nil}
			var discoveryErr error
			if !snapshot.Disabled {
				if c.BudgetRLS != nil {
					snapshot.Rls = c.BudgetRLS.service
					// Keep signing for the outgoing replicas until the operator
					// removes the old backend after all Gateways have restarted.
					snapshot.Rollout = c.Settings.DatabaseURLSecretName != ""
				}
				if snapshot.Rls == nil || snapshot.Rollout {
					snapshot.BlockUnmatched = cfg["onNoMatchingBudget"] == "Block"
				}
				var all []*core.Namespace
				if from, _, _ := unstructured.NestedString(cfg, "discovery", "namespaces", "from"); from == "All" || from == "Selector" {
					all = krt.Fetch(ctx, c.Namespaces)
				}
				var namespaces sets.Set[string]
				namespaces, discoveryErr = budgets.Namespaces(p.Namespace, cfg, all)
				for _, ns := range sets.List(namespaces) {
					for _, b := range index.Fetch(ctx, ns) {
						snapshot.Entries = append(snapshot.Entries, budgetEntries(b, keys, snapshot)...)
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
			// Authentication remains active even when the dimensions ConfigMap
			// is invalid or enforcement is disabled.
			var policies []*api.Policy
			// An invalid selector must neither mask an inherited budget nor remove authentication.
			if discoveryErr == nil {
				policies = append(policies, base)
			}
			var authErr error
			if t := p.Spec.Traffic; t != nil && t.APIKeyAuthentication != nil {
				auth, err := processAPIKeyAuthenticationPolicy(PolicyCtx{Krt: ctx, Collections: c, CredentialResolver: credentials}, t.APIKeyAuthentication, t.Phase, "enterprise/"+getTrafficPolicyName(p.Namespace, p.Name), id)
				authErr = err
				auth.Name, auth.Inheritance, auth.CreationTimestamp = base.Name, base.Inheritance, base.CreationTimestamp
				// Keep plaintext credentials out of shared policy snapshots and xDS.
				for _, key := range auth.GetTraffic().GetApiKeyAuth().ApiKeys {
					if key.Key != "" {
						key.KeyHash = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(key.Key)))
						key.Key = ""
					}
				}
				policies = append(policies, auth)
			}
			_, out := attachPolicy(ctx, p, c, input.References, policies, authErr, true)
			return out
		}, c.KrtOpts.ToOptions("policies/BudgetEnforcement")...)
	}
	return AgwPlugin{ContributesPolicies: map[schema.GroupKind]PolicyPlugin{nativeGV.WithKind("EnterpriseAgentgatewayBudget").GroupKind(): {Build: build}}}
}

func budgetKeys(cm *core.ConfigMap) budgets.Dimensions {
	if cm == nil || cm.DeletionTimestamp != nil {
		return nil
	}
	return budgets.Keys(cm.Data[dimensions.Key])
}

func budgetEntries(b *nativeObject, keys budgets.Dimensions, snapshot *api.BudgetEnforcement) []*api.BudgetEnforcement_Entry {
	if b.GetDeletionTimestamp() != nil {
		return nil
	}
	items, problem := budgets.Entries(b, keys)
	if problem != nil {
		return nil
	}
	var out []*api.BudgetEnforcement_Entry
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		subject, _, _ := unstructured.NestedStringMap(item, "subject")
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
		if snapshot.Rls != nil {
			if entry.Alignment == "Fixed" && entry.OnExceeded != "Degrade" {
				entry.RlsDomain = string(b.GetUID())
			}
			if !snapshot.Rollout {
				if entry.RlsDomain == "" {
					continue
				}
				entry.BlockUnresolved = false
			}
		}
		out = append(out, entry)
	}
	return out
}
