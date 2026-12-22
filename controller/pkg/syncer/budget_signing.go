package syncer

import (
	"time"

	"google.golang.org/protobuf/proto"
	"istio.io/istio/pkg/kube/krt"

	ir "github.com/agentgateway/agentgateway/controller/pkg/agentgateway/ir"
	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/budgets/rls"
	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
)

// Only sign the final Gateway-specific copy. Global resources must never
// receive an RLS capability. Refresh before the previous time slot expires.
func signedBudgetResources(resources krt.Collection[ir.AgwResource], signer *plugins.BudgetRLS, opts krtutil.KrtOptions) krt.Collection[ir.AgwResource] {
	refresh := krt.NewRecomputeTrigger(true)
	go func() {
		ticker := time.NewTicker(rls.Rotation / 2)
		defer ticker.Stop()
		for {
			select {
			case <-opts.Stop:
				return
			case <-ticker.C:
				refresh.TriggerRecomputation()
			}
		}
	}()
	return krt.NewCollection(resources, func(ctx krt.HandlerContext, item ir.AgwResource) *ir.AgwResource {
		if item.Resource.GetPolicy().GetTraffic().GetBudgetEnforcement().GetRls() == nil {
			return &item
		}
		if item.Gateway.Namespace == "" || item.Gateway.Name == "" {
			return nil
		}
		refresh.MarkDependant(ctx)
		item.Resource = proto.CloneOf(item.Resource)
		for _, e := range item.Resource.GetPolicy().GetTraffic().GetBudgetEnforcement().Entries {
			if e.RlsDomain != "" {
				e.RlsDomain = signer.Sign(e.RlsDomain)
			}
		}
		return &item
	}, opts.ToOptions("xds/AuthorizedBudgets")...)
}
