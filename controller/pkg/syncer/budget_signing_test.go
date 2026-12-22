package syncer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	"k8s.io/apimachinery/pkg/types"

	"github.com/agentgateway/agentgateway/api"
	ir "github.com/agentgateway/agentgateway/controller/pkg/agentgateway/ir"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
)

func TestBudgetSigning(t *testing.T) {
	stop := t.Context().Done()
	opts := krtutil.NewKrtOptions(stop, nil)
	signer := plugins.NewBudgetRLS("controller", 8083, []byte("ca"), make([]byte, 32))
	entry := &api.BudgetEnforcement_Entry{RlsDomain: "uid"}
	snapshot := &api.BudgetEnforcement{Entries: []*api.BudgetEnforcement_Entry{entry}, Rls: &api.BudgetEnforcement_RateLimitService{}}
	traffic := &api.TrafficPolicySpec{Kind: &api.TrafficPolicySpec_BudgetEnforcement{BudgetEnforcement: snapshot}}
	p := &api.Policy{Key: "budget", Kind: &api.Policy_Traffic{Traffic: traffic}}
	resource := &api.Resource{Kind: &api.Resource_Policy{Policy: p}}
	gw := types.NamespacedName{Namespace: "a", Name: "one"}
	input := krt.NewMutableCollection(nil, []ir.AgwResource{{Resource: resource}, {Resource: resource, Gateway: gw}}, opts.ToOptions("input")...)
	signed := signedBudgetResources(input.AsCollection(), signer, opts)
	require.True(t, signed.WaitUntilSynced(stop))
	items := signed.List()
	require.Len(t, items, 1)
	require.Equal(t, gw, items[0].Gateway)
	domain := items[0].Resource.GetPolicy().GetTraffic().GetBudgetEnforcement().Entries[0].RlsDomain
	require.Len(t, domain, len("uid.")+64)
	require.Equal(t, "uid", entry.RlsDomain)
	input.DeleteObject(items[0].ResourceName())
	require.Eventually(t, func() bool { return len(signed.List()) == 0 }, 5*time.Second, 10*time.Millisecond)
}
