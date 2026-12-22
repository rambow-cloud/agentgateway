package enterprise

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
)

// Read a fresh snapshot per request. A late informer event must never restore
// removed objects or grants. Keep the configured order across parallel reads.
func (a Operator) scopedLists(ctx context.Context, gvr schema.GroupVersionResource, scope []string, opts metav1.ListOptions) ([]*unstructured.UnstructuredList, bool) {
	results := make([]*unstructured.UnstructuredList, len(scope))
	workqueue.ParallelizeUntil(ctx, 8, len(scope), func(i int) {
		query, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		list, err := a.Client.Resource(gvr).Namespace(scope[i]).List(query, opts)
		if err == nil {
			results[i] = list
		} else if apierrors.IsNotFound(err) && (gvr == enterprisePolicies || gvr == enterpriseModels || gvr == enterpriseBackends) {
			// The native installation doesn't require these optional CRDs.
			results[i] = &unstructured.UnstructuredList{}
		}
	})
	available := results[:0]
	for _, list := range results {
		if list != nil {
			available = append(available, list)
		}
	}
	return available, len(available) != len(scope)
}
