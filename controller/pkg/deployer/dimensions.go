package deployer

import (
	"fmt"
	"sync"

	"istio.io/istio/pkg/kube/kclient"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// The control plane namespace need not match discoveryNamespaceSelectors.
// Watch only the named object, independent of tenant discovery.
type dimensionSource struct {
	client    kclient.Client[*corev1.ConfigMap]
	namespace string

	mu       sync.Mutex
	uid      types.UID
	raw      string
	defaults map[string]any
	err      error
}

func watchDimensions(cli apiclient.Client, inputs *Inputs) *dimensionSource {
	if inputs == nil || inputs.ControlPlane.ControlPlaneNs == "" {
		return nil
	}
	ns := inputs.ControlPlane.ControlPlaneNs
	return &dimensionSource{namespace: ns, client: kclient.NewFiltered[*corev1.ConfigMap](cli, kclient.Filter{
		Namespace: ns, FieldSelector: fields.OneTermEqualSelector("metadata.name", dimensions.Name).String(),
	})}
}

func (gp *GatewayParameters) WatchProxyDefaults(handler cache.ResourceEventHandler) {
	g := gp.agwHelmValuesGenerator
	if g == nil {
		return
	}
	if g.database != nil && g.database.source != nil {
		g.database.source.AddEventHandler(handler)
	}
	if g.dimensions != nil {
		g.dimensions.client.AddEventHandler(handler)
	}
}

func (s *dimensionSource) current() (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cm := s.client.Get(dimensions.Name, s.namespace)
	if cm == nil {
		s.defaults, s.raw, s.err = nil, "", nil
		return nil, nil
	}
	if cm.UID != s.uid {
		s.uid, s.defaults, s.raw, s.err = cm.UID, nil, "", nil
	}
	raw, found := cm.Data[dimensions.Key]
	if !found && s.defaults == nil {
		return nil, nil
	}
	if raw == s.raw && (s.defaults != nil || s.err != nil) {
		return s.defaults, s.err
	}
	s.raw = raw
	cfg, err := dimensions.Parse(raw)
	if err == nil {
		var defaults map[string]any
		defaults, err = cfg.Expressions()
		if err == nil {
			s.defaults, s.err = defaults, nil
			return defaults, nil
		}
	}
	// Reject an invalid update without blocking unrelated Gateway changes.
	logger.Error("rejecting budget dimensions", "namespace", s.namespace, "resourceVersion", cm.ResourceVersion, "error", err)
	if s.defaults == nil {
		s.err = fmt.Errorf("%w: no valid version of %s/%s", ErrResourceUnavailable, s.namespace, dimensions.Name)
	}
	return s.defaults, s.err
}
