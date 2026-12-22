package syncer

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/api"
	ir "github.com/agentgateway/agentgateway/controller/pkg/agentgateway/ir"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/extensions"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
	"github.com/agentgateway/agentgateway/controller/pkg/wellknown"
)

func TestClassBudgetSigning(t *testing.T) {
	opts := krtutil.NewKrtOptions(t.Context().Done(), nil)
	const controller = "test.io/agentgateway"
	const ns = "system"
	gws := krt.NewMutableCollection[*gwv1.Gateway](nil, nil, opts.ToOptions("gws")...)
	classes := krt.NewMutableCollection[*gwv1.GatewayClass](nil, nil, opts.ToOptions("classes")...)
	secrets := krt.NewMutableCollection[*core.Secret](nil, nil, opts.ToOptions("credentials")...)
	resources := krt.NewMutableCollection[ir.AgwResource](nil, nil, opts.ToOptions("snapshots")...)
	c := &plugins.AgwCollections{ControllerName: controller, SystemNamespace: ns, Gateways: gws.AsCollection(), GatewayClasses: classes.AsCollection()}
	signer := plugins.NewClassBudgetRLS(c, secrets.AsCollection(), 8099)
	signed := signedBudgetResources(resources.AsCollection(), signer, opts)
	require.True(t, signed.WaitUntilSynced(t.Context().Done()))
	identities := map[string]*core.Secret{}
	shared := &api.BudgetEnforcement{Rls: &api.BudgetEnforcement_RateLimitService{}, Entries: []*api.BudgetEnforcement_Entry{{RlsDomain: "shared"}}}
	policy := func(key string, snapshot *api.BudgetEnforcement) *api.Resource {
		p := &api.Policy{Key: key, Kind: &api.Policy_Traffic{Traffic: &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_BudgetEnforcement{BudgetEnforcement: snapshot}}}}
		return &api.Resource{Kind: &api.Resource_Policy{Policy: p}}
	}
	for _, name := range []string{"a", "b"} {
		class := &gwv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: gwv1.GatewayClassSpec{ControllerName: controller}}
		classes.UpdateObject(class)
		gw := &gwv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name}, Spec: gwv1.GatewaySpec{GatewayClassName: gwv1.ObjectName(name)}}
		gws.UpdateObject(gw)
		data, err := extensions.NewIdentity(extensions.Host(name, ns))
		require.NoError(t, err)
		secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "rate-limiter-identity-" + name,
			Labels:          map[string]string{extensions.ManagedLabel: "true", extensions.ClassLabel: name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(class, wellknown.GatewayClassGVK)}}, Data: data}
		identities[name] = secret
		secrets.UpdateObject(secret)
		resources.UpdateObject(ir.AgwResource{Gateway: types.NamespacedName{Namespace: "team", Name: name}, Resource: policy("budget", shared)})
	}
	check := func(disabled string) {
		t.Helper()
		require.Eventually(t, func() bool {
			items := signed.List()
			if len(items) != 2 {
				return false
			}
			for _, item := range items {
				name := item.Gateway.Name
				got := item.Resource.GetPolicy().GetTraffic().GetBudgetEnforcement()
				if name == disabled {
					if !got.Disabled || got.Rls != nil || len(got.Entries) != 0 {
						return false
					}
					continue
				}
				data := identities[name].Data
				if got.Rls == nil || got.Rls.Address != "https://rate-limiter-"+name+".system.svc:8099" || !bytes.Equal(got.Rls.CaCert, data["ca.crt"]) || len(got.Entries) != 1 || got.Entries[0].RlsDomain != rls.Domain(data["signing-key"], "shared") {
					return false
				}
			}
			return true
		}, 5*time.Second, 10*time.Millisecond)
	}
	check("")
	stale := identities["a"].DeepCopy()
	stale.OwnerReferences[0].UID = "old"
	secrets.UpdateObject(stale)
	check("a")
	next := identities["a"].DeepCopy()
	next.Data["signing-key"] = bytes.Repeat([]byte("x"), 32)
	identities["a"] = next
	secrets.UpdateObject(next)
	check("")
	secrets.DeleteObject(ns + "/" + next.Name)
	check("a")
	require.Equal(t, "shared", shared.Entries[0].RlsDomain)
	require.Empty(t, shared.Rls.Address)
	pg := &api.BudgetEnforcement{Rls: shared.Rls, Entries: []*api.BudgetEnforcement_Entry{{RlsDomain: "shared"}}, Rollout: true, BlockUnmatched: true}
	resources.UpdateObject(ir.AgwResource{Gateway: types.NamespacedName{Namespace: "team", Name: "a"}, Resource: policy("budget", pg)})
	require.Eventually(t, func() bool {
		for _, item := range signed.List() {
			if item.Gateway.Name == "a" {
				b := item.Resource.GetPolicy().GetTraffic().GetBudgetEnforcement()
				return b.Rollout && b.RlsUnavailable && b.Rls == nil && b.BlockUnmatched && len(b.Entries) == 1 && b.Entries[0].RlsDomain == ""
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}
