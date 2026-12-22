package enterprise

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/cache"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestRateLimitNames(t *testing.T) {
	b := contractSample(t, "budget")
	for name, expected := range map[string]string{"global": "agw-budget-global-7aba6a5b", "per-key-budgets": "agw-budget-per-key-budgets-2bb39e2a"} {
		b.SetName(name)
		require.Equal(t, expected, rateLimitName(b))
	}
	b.SetName(strings.Repeat("x", 42) + "-end")
	require.Empty(t, validation.IsDNS1123Subdomain(rateLimitName(b)))
}

func TestRateLimitFailure(t *testing.T) {
	err := apierrors.NewForbidden(rateLimitConfigs.GroupResource(), "entry", errors.New("credential"))
	message := rateLimitFailure(err)
	require.Contains(t, message, "Forbidden (HTTP 403)")
	require.NotContains(t, message, "credential")
	require.Contains(t, rateLimitFailure(errRateLimitOwner), "different owner")
}

func TestRateLimitWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := contractCluster(t)
	op := Operator{Client: client, Namespace: systemNS}
	in := discoveryFixture(t)
	_, err := client.Resource(gatewayClasses).Create(ctx, in.classes[0], metav1.CreateOptions{})
	check(t, err)
	_, err = op.namespaced(inventory["traffic.gateway"]).Create(ctx, in.gateways[0], metav1.CreateOptions{})
	check(t, err)
	_, err = op.namespaced(configMaps).Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "attributes: [{id: virtualKey, expression: apiKey.id}]"}}}, metav1.CreateOptions{})
	check(t, err)
	p := in.policies[0]
	p.Object["spec"].(fields)["targetRefs"] = []any{fields{"kind": "Gateway", "name": "proxy", "group": gatewayGroup}}
	_, err = op.namespaced(enterprisePolicies).Create(ctx, p, metav1.CreateOptions{})
	check(t, err)
	budgets := op.namespaced(enterpriseBudgets)
	sample := in.budgets[0]
	items := objects(sample.Object["spec"].(fields), "budgets")
	items[0]["subject"] = fields{"virtualKey": "*"}
	items[1]["window"] = fields{"alignment": "Calendar", "unit": "Month"}
	b, err := budgets.Create(ctx, sample, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	controller := BudgetStatusController{Operator: op, RLS: true, RateLimitAPI: true, RateLimitDelivery: true}
	done := make(chan error, 1)
	go func() { done <- controller.Start(ctx) }()
	configs := op.namespaced(rateLimitConfigs)
	get := func() *object {
		config, err := configs.Get(ctx, rateLimitName(b), metav1.GetOptions{})
		check(t, err)
		return config
	}
	wait := func(reason string) {
		t.Helper()
		require.Eventually(t, func() bool {
			current, e := budgets.Get(ctx, b.GetName(), metav1.GetOptions{})
			if e != nil {
				return false
			}
			s, e := statusOf(current)
			c := meta.FindStatusCondition(s.Conditions, "Enforced")
			return e == nil && c != nil && c.Reason == reason && c.ObservedGeneration == current.GetGeneration()
		}, 15*time.Second, 50*time.Millisecond, reason)
	}
	wait("EnforcementUnavailable")
	first := get()
	require.True(t, metav1.IsControlledBy(first, b))
	raw := first.Object["spec"].(fields)["raw"].(fields)
	require.Len(t, objects(raw, "rateLimits"), 1)
	root := objects(raw, "descriptors")[0]
	leaf := objects(root, "descriptors")[0]
	require.NotContains(t, leaf, "value")
	require.Equal(t, "DAY", value(leaf, "rateLimit", "unit"))
	require.Equal(t, int64(100000), leaf["rateLimit"].(fields)["requestsPerUnit"])
	b, err = budgets.Get(ctx, b.GetName(), metav1.GetOptions{})
	check(t, err)
	objects(b.Object["spec"].(fields), "budgets")[1]["window"] = fields{"unit": "Week"}
	b, err = budgets.Update(ctx, b, metav1.UpdateOptions{})
	check(t, err)
	wait("RateLimitConfigPending")
	c := get()
	require.Greater(t, c.GetGeneration(), first.GetGeneration())
	set := func(generation int64, state string) {
		c.Object["status"] = fields{"state": state, "observedGeneration": generation}
		c, err = configs.UpdateStatus(ctx, c, metav1.UpdateOptions{})
		check(t, err)
	}
	set(c.GetGeneration(), "REJECTED")
	wait("RateLimitConfigRejected")
	set(first.GetGeneration(), "ACCEPTED")
	wait("RateLimitConfigPending")
	set(c.GetGeneration(), "ACCEPTED")
	wait("Enforced")
	var unavailable metav1.Condition
	BudgetStatusController{}.rateLimitState(c, &unavailable)
	require.Equal(t, "EnforcementUnavailable", unavailable.Reason)
	change := func(window fields) {
		current, e := budgets.Get(ctx, b.GetName(), metav1.GetOptions{})
		check(t, e)
		for _, item := range objects(current.Object["spec"].(fields), "budgets") {
			item["window"] = window
		}
		_, e = budgets.Update(ctx, current, metav1.UpdateOptions{})
		check(t, e)
	}
	change(fields{"unit": "Month", "alignment": "Calendar"})
	wait("EnforcementUnavailable")
	require.Empty(t, get().Object["spec"].(fields)["raw"])
	change(fields{"unit": "Day"})
	wait("RateLimitConfigPending")
	c = get()
	require.Len(t, objects(c.Object["spec"].(fields)["raw"].(fields), "descriptors"), 2)
	cancel()
	check(t, <-done)
	// A new budget with the same name must not claim the old UID's config.
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	controller.limits = store
	fresh, err := controller.applyRateLimit(t.Context(), b, nil)
	require.NoError(t, err)
	require.Nil(t, fresh)
	check(t, store.Add(c))
	replacement := b.DeepCopy()
	replacement.SetUID("replacement")
	_, err = controller.applyRateLimit(t.Context(), replacement, nil)
	require.ErrorContains(t, err, "different owner")
	current, err := configs.Get(t.Context(), c.GetName(), metav1.GetOptions{})
	check(t, err)
	require.Equal(t, c.GetResourceVersion(), current.GetResourceVersion())
}

func TestRLSDegrade(t *testing.T) {
	b := contractSample(t, "budget")
	entries := objects(b.Object["spec"].(fields), "budgets")
	entries[0]["onBudgetExceeded"] = "Degrade"
	c := metav1.Condition{Status: metav1.ConditionTrue}
	rlsCondition(b, &c)
	require.Equal(t, metav1.ConditionFalse, c.Status)
	require.Equal(t, "EnforcementUnavailable", c.Reason)
	require.Contains(t, c.Message, "Degrade")
	spec := rateLimitSpec(b, map[string]string{"virtualKey": "apiKey.id"})
	require.Len(t, objects(spec["raw"].(fields), "descriptors"), 1)
	entries[1]["onBudgetExceeded"] = "Degrade"
	require.Nil(t, rateLimitSpec(b, nil))
}
