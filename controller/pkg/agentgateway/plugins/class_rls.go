package plugins

import (
	"fmt"
	"time"

	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/ptr"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/extensions"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
)

// Watch credentials independently of the Gateway namespace filter. Never
// expose private keys or signed capabilities via the admin KRT debugger.
func classCredentials(c *AgwCollections) krt.Collection[*core.Secret] {
	opts := c.KrtOpts
	opts.Debugger = nil
	return krt.WrapClient(kclient.NewFiltered[*core.Secret](c.Client, kclient.Filter{
		Namespace: c.SystemNamespace, LabelSelector: extensions.ManagedLabel + "=true",
	}), opts.ToOptions("informer/BudgetIdentities")...)
}

// Resolve the service only after a policy has been projected onto one
// Gateway. A cross-namespace budget can be selected by unrelated classes.
func NewClassBudgetRLS(c *AgwCollections, secrets krt.Collection[*core.Secret], port uint16) *BudgetRLS {
	return &BudgetRLS{service: &api.BudgetEnforcement_RateLimitService{}, resolve: func(ctx krt.HandlerContext, id types.NamespacedName) *BudgetRLS {
		gw := ptr.Flatten(krt.FetchOne(ctx, c.Gateways, krt.FilterObjectName(id)))
		if gw == nil || gw.DeletionTimestamp != nil {
			return nil
		}
		name := string(gw.Spec.GatewayClassName)
		class := ptr.Flatten(krt.FetchOne(ctx, c.GatewayClasses, krt.FilterKey(name)))
		if class == nil || class.UID == "" || class.DeletionTimestamp != nil || string(class.Spec.ControllerName) != c.ControllerName {
			return nil
		}
		suffix := extensions.Suffix(name)
		ref := c.SystemNamespace + "/rate-limiter-identity-" + suffix
		secret := ptr.Flatten(krt.FetchOne(ctx, secrets, krt.FilterKey(ref)))
		if secret == nil || secret.DeletionTimestamp != nil || secret.Labels[extensions.ClassLabel] != suffix || secret.Labels[extensions.ManagedLabel] != "true" {
			return nil
		}
		owner := metav1.GetControllerOf(secret)
		host := extensions.Host(name, c.SystemNamespace)
		if owner == nil || owner.UID != class.UID || owner.Kind != "GatewayClass" || owner.Name != name || owner.APIVersion != "gateway.networking.k8s.io/v1" || !extensions.ValidIdentity(secret.Data, host, time.Now()) {
			return nil
		}
		return &BudgetRLS{service: &api.BudgetEnforcement_RateLimitService{
			Address: fmt.Sprintf("https://%s:%d", host, port), CaCert: secret.Data["ca.crt"],
		}, sign: func(uid string) string { return rls.Domain(secret.Data["signing-key"], uid) }}
	}}
}

// Bind only a private copy of the policy. Without a class identity, keep
// PostgreSQL enforcement active and let the RLS backend fail open.
func (b *BudgetRLS) Bind(ctx krt.HandlerContext, id types.NamespacedName, snapshot *api.BudgetEnforcement) {
	if b.resolve != nil {
		b = b.resolve(ctx, id)
	}
	if b == nil {
		if !snapshot.Rollout {
			*snapshot = api.BudgetEnforcement{Disabled: true}
			return
		}
		snapshot.Rls = nil
		snapshot.RlsUnavailable = true
		for _, entry := range snapshot.Entries {
			entry.RlsDomain = ""
		}
		return
	}
	snapshot.Rls = b.service
	for _, entry := range snapshot.Entries {
		if entry.RlsDomain != "" {
			entry.RlsDomain = b.sign(entry.RlsDomain)
		}
	}
}
