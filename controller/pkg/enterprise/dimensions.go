package enterprise

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
var trafficBindings = enterpriseBudgets.GroupVersion().WithResource("enterpriseagentgatewayrolebindings")

func dimensionIDs(cfg dimensions.Config) sets.Set[string] {
	ids := sets.New[string]()
	for _, d := range slices.Concat(cfg.Hierarchy, cfg.Attributes) {
		ids.Insert(d.ID)
	}
	return ids
}

// Removing a shared dimension needs a complete reference check. Never
// disclose the object, namespace, or subject that prevented deletion.
func (a API) dimensionInUse(ctx context.Context, removed sets.Set[string]) (bool, error) {
	for _, gvr := range []schema.GroupVersionResource{enterpriseBudgets, trafficBindings, managementPolicies} {
		options := metav1.ListOptions{Limit: 200}
		for {
			list, err := a.Client.Resource(gvr).List(ctx, options)
			if apierrors.IsNotFound(err) && gvr != enterpriseBudgets {
				break
			}
			if err != nil {
				return false, err
			}
			for _, o := range list.Items {
				spec, _ := o.Object["spec"].(fields)
				if gvr == managementPolicies {
					for _, grant := range objects(spec, "grants") {
						for _, constraint := range objects(grant, "constraints") {
							for _, rule := range objects(constraint, "all") {
								if name, ok := strings.CutPrefix(value(rule, "attribute"), "subject."); ok && removed.Has(name) {
									return true, nil
								}
							}
						}
					}
					continue
				}
				collection, key := "budgets", "subject"
				if gvr == trafficBindings {
					collection, key = "subjects", "dimensions"
				}
				for _, item := range objects(spec, collection) {
					refs, _ := item[key].(fields)
					for name := range refs {
						if removed.Has(name) {
							return true, nil
						}
					}
				}
			}
			options.Continue = list.GetContinue()
			if options.Continue == "" {
				break
			}
		}
	}
	return false, nil
}

func (a API) dimensionConfig(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	write := r.Method == http.MethodPut
	if !write && r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", 405)
		return
	}
	allow := a.caller.coarse(a.CostManagement, !a.DisableCostWrites)
	if a.Identity == nil || allow == nil || !allow("budgets", "list", "") || (write && !allow("budgets", "create", "")) {
		http.Error(w, "Dimensions unavailable", 403)
		return
	}
	var cfg dimensions.Config
	if write {
		if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") == "" || len(r.Header.Values("If-None-Match")) != 0 {
			http.Error(w, "Expected one configuration version", 428)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		problems, parseErr := kjson.UnmarshalStrict(raw, &cfg)
		if err != nil || parseErr != nil || len(problems) > 0 || (cfg.Hierarchy == nil && cfg.Attributes == nil) {
			http.Error(w, "Expected hierarchy or attributes", 400)
			return
		}
		if _, err = cfg.Expressions(); err != nil {
			http.Error(w, err.Error(), 422)
			return
		}
	}
	cm := a.Client.Resource(configMaps).Namespace(a.Identity.controllerNamespace)
	obj, err := cm.Get(ctx, dimensions.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		http.Error(w, "Budget dimensions not installed", 404)
		return
	}
	if err != nil {
		http.Error(w, "Cannot load dimensions", 503)
		return
	}
	old, err := dimensions.Parse(value(obj.Object, "data", dimensions.Key))
	if err != nil {
		http.Error(w, "Invalid dimensions ConfigMap", 422)
		return
	}
	if !write {
		respond(w, fields{"source": a.Identity.controllerNamespace + "/" + dimensions.Name, "ordered": true, "value": old, "resourceVersion": obj.GetResourceVersion(), "editable": allow("budgets", "create", "")})
		return
	}
	if obj.GetResourceVersion() != r.Header.Get("If-Match") {
		http.Error(w, "Reload dimensions before saving", 412)
		return
	}
	if removed := dimensionIDs(old).Difference(dimensionIDs(cfg)); removed.Len() > 0 {
		if !slices.Contains(a.Identity.namespaces, metav1.NamespaceAll) {
			http.Error(w, "Removing a dimension requires cluster-wide reference visibility", 403)
			return
		}
		used, err := a.dimensionInUse(ctx, removed)
		if err != nil {
			http.Error(w, "Cannot verify dimension references", 503)
			return
		}
		if used {
			http.Error(w, "A removed dimension is still referenced", 409)
			return
		}
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		http.Error(w, "Cannot encode dimensions", 422)
		return
	}
	obj.Object["data"].(fields)[dimensions.Key] = string(raw)
	options := metav1.UpdateOptions{}
	if r.URL.RawQuery != "" {
		if r.URL.RawQuery != "dryRun=All" {
			http.Error(w, "Unsupported save option", 400)
			return
		}
		options.DryRun = []string{metav1.DryRunAll}
	}
	updated, err := cm.Update(ctx, obj, options)
	if apierrors.IsConflict(err) {
		http.Error(w, "Reload dimensions before saving", 412)
		return
	}
	if err != nil {
		http.Error(w, "Cannot save dimensions", 503)
		return
	}
	respond(w, fields{"source": a.Identity.controllerNamespace + "/" + dimensions.Name, "ordered": true, "value": cfg, "resourceVersion": updated.GetResourceVersion(), "editable": true})
}
