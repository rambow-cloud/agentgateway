package enterprise

import (
	"context"
	"errors"
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic/dynamicinformer"

	budgetconfig "github.com/agentgateway/agentgateway/controller/pkg/budgets"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// RunRateLimitConfigs runs on every RLS replica. This account can write
// RateLimitConfig status, but cannot edit the configs or their budgets.
func (o Operator) RunRateLimitConfigs(ctx context.Context, replace func(string, []any) error, ready func()) error {
	f := dynamicinformer.NewDynamicSharedInformerFactory(o.Client, 0)
	owners := f.ForResource(enterpriseBudgets).Informer()
	configs := f.ForResource(rateLimitConfigs).Informer()
	config := o.dimensionsInformer()
	loaded := sets.New[string]()
	return watchInformers(ctx, "rate-limiter", func(ctx context.Context) error {
		var keys budgetconfig.Dimensions
		var expressions map[string]string
		if item, found, err := config.GetStore().GetByKey(o.Namespace + "/" + dimensions.Name); err != nil {
			return err
		} else if found && item.(*object).GetDeletionTimestamp() == nil {
			cm := item.(*object)
			keys = budgetconfig.Keys(value(cm.Object, "data", dimensions.Key))
			if keys != nil {
				expressions = rlsExpressions(cm)
			}
		}
		active := sets.New[string]()
		var statuses []*object
		for _, item := range owners.GetStore().List() {
			b := item.(*object)
			if b.GetDeletionTimestamp() != nil {
				continue
			}
			cached, found, err := configs.GetStore().GetByKey(b.GetNamespace() + "/" + rateLimitName(b))
			if err != nil {
				return err
			}
			if !found || !ownedRateLimit(cached.(*object), b) {
				continue
			}
			current := cached.(*object)
			state, message := "ACCEPTED", ""
			uid := string(b.GetUID())
			descriptors, ok := verifiedDescriptors(b, current, keys, expressions)
			if !ok || replace(uid, descriptors) != nil {
				state, message = "REJECTED", "RateLimitConfig does not match the current budget and dimensions."
			} else if len(descriptors) > 0 {
				active.Insert(uid)
			}
			status := fields{"state": state, "message": message, "observedGeneration": current.GetGeneration()}
			if !reflect.DeepEqual(current.Object["status"], status) {
				update := current.DeepCopy()
				update.Object["status"] = status
				statuses = append(statuses, update)
			}
		}
		// Withdraw obsolete UIDs before any potentially slow status writes.
		for uid := range loaded.Difference(active) {
			if err := replace(uid, nil); err != nil {
				return err
			}
		}
		loaded = active
		if ready != nil {
			ready()
			ready = nil
		}
		var failures []error
		for _, update := range statuses {
			_, err := o.Client.Resource(rateLimitConfigs).Namespace(update.GetNamespace()).UpdateStatus(ctx, update, metav1.UpdateOptions{})
			if err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}, owners, configs, config)
}

// The CRD preserves unknown fields. Never evaluate raw actions or accept
// limits supplied by the config alone, even when the owner reference matches.
func verifiedDescriptors(b, config *object, keys budgetconfig.Dimensions, expressions map[string]string) ([]any, bool) {
	var expected fields
	if keys != nil {
		if _, problem := budgetconfig.Entries(b, keys); problem == nil {
			expected = rateLimitSpec(b, expressions)
		}
	}
	if expected == nil {
		return nil, reflect.DeepEqual(config.Object["spec"], fields{"raw": fields{}})
	}
	if !reflect.DeepEqual(config.Object["spec"], expected) {
		return nil, false
	}
	return expected["raw"].(fields)["descriptors"].([]any), true
}
