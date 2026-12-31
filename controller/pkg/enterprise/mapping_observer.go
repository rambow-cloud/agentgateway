package enterprise

import (
	"context"
	"errors"
	"log/slog"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

// This optional inventory is independent of the caller's list permissions.
// Only publish complete snapshots. The database expires failed scans.
func (a API) StartMappingObserver(ctx context.Context) error {
	if a.Identity == nil || a.Mappings == nil || a.Identity.cluster == "" || len(a.Identity.namespaces) == 0 || !a.CostManagement || (a.Directory == nil && a.Identity.directory == nil) {
		return errors.New("mapping observation requires OIDC, a local cluster, cost management and a shared directory")
	}
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			if err := a.observeMappings(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("resource mapping inventory refresh failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (a API) observeMappings(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id := a.Identity
	var ticket string
	if err := a.Mappings.QueryRow(ctx, "SELECT agw_directory_scan(current_schema(),$1)::text", id.cluster).Scan(&ticket); err != nil {
		return err
	}
	cm, err := a.Client.Resource(configMaps).Namespace(id.controllerNamespace).Get(ctx, dimensions.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	cfg, err := dimensions.Parse(value(cm.Object, "data", dimensions.Key))
	if err != nil {
		return err
	}
	if _, err := cfg.Expressions(); err != nil {
		return err
	}
	gvr := inventory["traffic.route"]
	lists, partial := a.scopedLists(ctx, gvr, id.namespaces, metav1.ListOptions{})
	if partial {
		return errors.New("incomplete route inventory")
	}
	resources := []fields{}
	for _, list := range lists {
		if list.GetContinue() != "" {
			return errors.New("incomplete route list")
		}
		for _, route := range list.Items {
			if route.GetDeletionTimestamp() == nil {
				resources = append(resources, fields{
					"api_version": gvr.GroupVersion().String(), "kind": "HTTPRoute",
					"namespace": route.GetNamespace(), "name": route.GetName(), "uid": route.GetUID(),
				})
			}
		}
	}
	_, err = a.Mappings.Exec(ctx, "SELECT agw_directory_observe(current_schema(),$1,$2::text::uuid,$3,$4)", id.cluster, ticket, resources, sets.List(dimensionIDs(cfg)))
	return err
}
