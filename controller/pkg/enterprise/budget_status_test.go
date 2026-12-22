package enterprise

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestPostgresBudgetStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := contractCluster(t)
	op := Operator{Client: client, Namespace: systemNS}
	in := discoveryFixture(t)
	_, err := client.Resource(gatewayClasses).Create(ctx, in.classes[0], metav1.CreateOptions{})
	check(t, err)
	_, err = op.namespaced(inventory["traffic.gateway"]).Create(ctx, in.gateways[0], metav1.CreateOptions{})
	check(t, err)
	b, err := op.namespaced(enterpriseBudgets).Create(ctx, in.budgets[0], metav1.CreateOptions{})
	check(t, err)
	other := in.budgets[1]
	entry := objects(other.Object["spec"].(fields), "budgets")[0]
	entry["name"] = "confidential"
	entry["subject"] = fields{"secret-dimension": "private"}
	entry["window"] = fields{"unit": "Month", "alignment": "Calendar", "timeZone": "America/Nowhere"}
	remote := client.Resource(enterpriseBudgets).Namespace("team-a")
	_, err = remote.Create(ctx, other, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	done := make(chan error, 1)
	go func() {
		done <- (BudgetStatusController{Operator: op, Filter: func(item any) bool { return item.(*object).GetNamespace() == systemNS }}).Start(ctx)
	}()
	condition := func(ns, kind, reason string) *object {
		t.Helper()
		var o *object
		require.Eventually(t, func() bool {
			o, err = client.Resource(enterpriseBudgets).Namespace(ns).Get(ctx, b.GetName(), metav1.GetOptions{})
			if err != nil {
				return false
			}
			s, err := statusOf(o)
			c := meta.FindStatusCondition(s.Conditions, kind)
			return err == nil && c != nil && c.Reason == reason && c.ObservedGeneration == o.GetGeneration()
		}, 10*time.Second, 50*time.Millisecond, "%s %s %s", ns, kind, reason)
		return o
	}
	before := condition(systemNS, "Enforced", "NotReferenced")
	stale := metav1.Condition{Type: "Accepted", Status: "True", Reason: "Valid", Message: "Stale"}
	require.True(t, apierrors.IsConflict((BudgetStatusController{Operator: op}).updateBudgetStatus(ctx, b, stale, metav1.Condition{Type: "Enforced", Status: "False", Reason: "Stale", Message: "Stale"})))
	p := in.policies[0]
	spec := p.Object["spec"].(fields)
	spec["targetRefs"] = []any{fields{"kind": "Gateway", "name": "proxy", "group": gatewayGroup}}
	spec["traffic"].(fields)["entBudgetEnforcement"] = fields{"discovery": fields{"namespaces": fields{"from": "All"}}}
	policies := op.namespaced(enterprisePolicies)
	_, err = policies.Create(ctx, p, metav1.CreateOptions{})
	check(t, err)
	condition(systemNS, "Enforced", "DimensionsConfigNotFound")
	config := op.namespaced(configMaps)
	cm, err := config.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "invalid"}}}, metav1.CreateOptions{})
	check(t, err)
	condition(systemNS, "Enforced", "DimensionsConfigInvalid")
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: [{id: virtualKey, expression: 'jwt.'}]"}
	cm, err = config.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	rejected := condition(systemNS, "Enforced", "InvalidDimensionExpression")
	require.NotContains(t, rejected.Object["status"].(fields)["conditions"].([]any)[1].(fields)["message"], "jwt.")
	cm.Object["data"] = fields{dimensions.Key: "hierarchy: [{id: virtualKey, expression: 'request.host'}]"}
	_, err = config.Update(ctx, cm, metav1.UpdateOptions{})
	check(t, err)
	after := condition(systemNS, "Enforced", "Enforced")
	status := after.Object["status"].(fields)
	for _, kind := range []string{"BackendDeprecated", "External"} {
		status["conditions"] = append(status["conditions"].([]any), fields{"type": kind, "status": "True", "reason": "RLSBudgetBackend", "message": "legacy", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)})
	}
	_, err = op.namespaced(enterpriseBudgets).UpdateStatus(ctx, after, metav1.UpdateOptions{})
	check(t, err)
	require.Eventually(t, func() bool {
		latest, e := op.namespaced(enterpriseBudgets).Get(ctx, after.GetName(), metav1.GetOptions{})
		if e != nil {
			return false
		}
		current, e := statusOf(latest)
		return e == nil && meta.FindStatusCondition(current.Conditions, "BackendDeprecated") == nil && meta.FindStatusCondition(current.Conditions, "External") != nil
	}, 10*time.Second, 50*time.Millisecond)
	prev, _ := statusOf(before)
	next, _ := statusOf(after)
	require.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(next.Conditions, "Enforced").Status)
	require.Equal(t, meta.FindStatusCondition(prev.Conditions, "Accepted"), meta.FindStatusCondition(next.Conditions, "Accepted"))
	current := condition("team-a", "Enforced", "EnforcementUnavailable")
	remoteStatus, _ := statusOf(current)
	require.Contains(t, meta.FindStatusCondition(remoteStatus.Conditions, "Enforced").Message, "secret-dimension")
	require.Contains(t, meta.FindStatusCondition(remoteStatus.Conditions, "Accepted").Message, "America/Nowhere")
	condition("team-a", "Accepted", "PartiallyValid")
	policyReason := func(reason string) {
		var message string
		t.Helper()
		require.Eventually(t, func() bool {
			policy, err := policies.Get(ctx, p.GetName(), metav1.GetOptions{})
			if err != nil {
				return false
			}
			s, _ := policy.Object["status"].(fields)
			for _, a := range objects(s, "ancestors") {
				for _, c := range objects(a, "conditions") {
					if c["type"] == "Accepted" && c["reason"] == reason {
						message = value(c, "message")
						return true
					}
				}
			}
			return false
		}, 10*time.Second, 50*time.Millisecond)
		require.NotContains(t, message, "confidential")
		require.NotContains(t, message, "secret-dimension")
	}
	policyReason("PartiallyValid")
	e := objects(current.Object["spec"].(fields), "budgets")[0]
	e["subject"] = fields{"virtualKey": "v"}
	e["window"].(fields)["timeZone"] = "America/Los_Angeles"
	_, err = remote.Update(ctx, current, metav1.UpdateOptions{})
	check(t, err)
	condition("team-a", "Accepted", "Valid")
	condition("team-a", "Enforced", "Enforced")
	policyReason("Valid")
	check(t, policies.Delete(ctx, p.GetName(), metav1.DeleteOptions{}))
	condition("team-a", "Enforced", "NotReferenced")
	cancel()
	require.NoError(t, <-done)
}

func TestRLSBudgetStatus(t *testing.T) {
	ctx := t.Context()
	op := Operator{Client: contractCluster(t), Namespace: systemNS}
	status := BudgetStatusController{Operator: op, RLS: true}
	in := discoveryFixture(t)
	resources := op.namespaced(enterpriseBudgets)
	sample := in.budgets[0]
	objects(sample.Object["spec"].(fields), "budgets")[0]["onUnresolvedSubject"] = "Block"
	b, err := resources.Create(ctx, sample, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	cm := &object{Object: fields{"data": fields{dimensions.Key: "hierarchy: [{id: virtualKey, expression: apiKey.id}]"}}}
	verify := func(reason string) {
		t.Helper()
		index := in.build()
		check(t, status.syncBudgets(ctx, []*object{b}, index, cm))
		b, err = resources.Get(ctx, b.GetName(), metav1.GetOptions{})
		check(t, err)
		s, err := statusOf(b)
		check(t, err)
		c := meta.FindStatusCondition(s.Conditions, "Enforced")
		require.NotNil(t, c)
		require.Equal(t, b.GetGeneration(), c.ObservedGeneration)
		require.Equal(t, reason, c.Reason)
		require.Equal(t, reason != "Enforced", c.Status == metav1.ConditionFalse)
		deprecated := meta.FindStatusCondition(s.Conditions, "BackendDeprecated")
		if status.RLS && reason != "NotReferenced" {
			require.NotNil(t, deprecated)
			require.Equal(t, "RLSBudgetBackend", deprecated.Reason)
			require.Equal(t, b.GetGeneration(), deprecated.ObservedGeneration)
		} else {
			require.Nil(t, deprecated)
		}
	}
	policies := in.policies
	in.policies = nil
	verify("NotReferenced")
	in.policies = policies
	verify("UnsupportedUnresolvedSubjectAction")
	in.policies = nil
	verify("NotReferenced")
	in.policies = policies
	verify("UnsupportedUnresolvedSubjectAction")
	rv := b.GetResourceVersion()
	verify("UnsupportedUnresolvedSubjectAction")
	require.Equal(t, rv, b.GetResourceVersion())
	change := func(window fields) {
		item := objects(b.Object["spec"].(fields), "budgets")[0]
		item["onUnresolvedSubject"] = "Allow"
		item["window"] = window
		b, err = resources.Update(ctx, b, metav1.UpdateOptions{FieldValidation: "Strict"})
		check(t, err)
	}
	change(fields{"unit": "Month", "alignment": "Calendar"})
	verify("EnforcementUnavailable")
	change(fields{"unit": "Day"})
	verify("RateLimitConfigNotApplied")
	data := cm.Object["data"].(fields)
	valid := data[dimensions.Key]
	data[dimensions.Key] = "hierarchy: [{id: virtualKey, expression: 'jwt.'}]"
	verify("EnforcementUnavailable")
	status.RLS = false
	verify("InvalidDimensionExpression")
	data[dimensions.Key] = valid
	verify("Enforced")
}
