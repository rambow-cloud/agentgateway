package plugins

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/api"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets"
)

func TestRLSBudgetProjection(t *testing.T) {
	var b nativeObject
	require.NoError(t, yaml.Unmarshal([]byte(`
apiVersion: enterpriseagentgateway.solo.io/v1alpha1
kind: EnterpriseAgentgatewayBudget
metadata: {name: limits, namespace: payments, uid: budget-uid}
spec:
  budgets:
  - name: monthly
    window: {alignment: Calendar, unit: Month}
  - name: user
    subject: {user: "*"}
    onUnresolvedSubject: Block
    window: {unit: Week}
  - name: lower
    onBudgetExceeded: Degrade
    window: {unit: Day}
`), &b))
	keys := budgets.Dimensions{"user": true}
	policy := &api.BudgetEnforcement{Rls: &api.BudgetEnforcement_RateLimitService{}}
	entries := budgetEntries(&b, keys, policy)
	require.Len(t, entries, 1)
	require.Equal(t, "budget-uid", entries[0].RlsDomain)
	require.Equal(t, "payments/limits/user", entries[0].Name)
	require.False(t, entries[0].BlockUnresolved)
	policy.Rollout = true
	both := budgetEntries(&b, keys, policy)
	require.Len(t, both, 3)
	require.Empty(t, both[0].RlsDomain)
	require.Equal(t, "budget-uid", both[1].RlsDomain)
	require.True(t, both[1].BlockUnresolved)
	require.Empty(t, both[2].RlsDomain)
	pg := budgetEntries(&b, keys, &api.BudgetEnforcement{})
	require.Len(t, pg, 3)
	require.True(t, pg[1].BlockUnresolved)
	require.Empty(t, pg[1].RlsDomain)
}
