package enterprise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
)

func (b budgetAccess) canWrite(ns, name string, spec fields) bool {
	entries, ok := spec["budgets"].([]any)
	if !ok || len(entries) == 0 {
		return false
	}
	for _, raw := range entries {
		entry, ok := raw.(fields)
		if !ok {
			return false
		}
		if _, _, manage := b.entry(ns, name, entry); !manage {
			return false
		}
	}
	return true
}

// Reject fractional input before the dynamic client re-encodes it. A float
// such as 18446744073709.001 would otherwise round to a valid whole dollar.
func invalidBudgetNumber(spec fields) string {
	for i, entry := range objects(spec, "budgets") {
		limit, _ := entry["limit"].(fields)
		if _, ok := limit["amount"].(int64); !ok {
			return fmt.Sprintf("spec.budgets[%d].limit.amount", i)
		}
		for j, rule := range objects(entry, "notifications") {
			if v, present := rule["thresholdPercent"]; present {
				if _, ok := v.(int64); !ok {
					return fmt.Sprintf("spec.budgets[%d].notifications[%d].thresholdPercent", i, j)
				}
			}
		}
	}
	return ""
}

// Do not copy admission errors into responses. They can include webhook
// credentials, other entries, or the full value of a failed CEL constraint.
func budgetWriteError(w http.ResponseWriter, err error) {
	switch {
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		http.Error(w, "Refresh before editing", http.StatusConflict)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		field := "spec.budgets"
		var status *apierrors.StatusError
		if errors.As(err, &status) && status.ErrStatus.Details != nil {
			for _, cause := range status.ErrStatus.Details.Causes {
				if cause.Field != "" {
					field = cause.Field
					break
				}
			}
		}
		http.Error(w, "Invalid budget at "+field, http.StatusUnprocessableEntity)
	case apierrors.IsNotFound(err), apierrors.IsForbidden(err):
		http.Error(w, "Budget unavailable", http.StatusForbidden)
	default:
		http.Error(w, "Budget service unavailable", http.StatusServiceUnavailable)
	}
}

func (a *API) writeBudget(ctx context.Context, w http.ResponseWriter, r *http.Request, name string) {
	deny := func() { http.Error(w, "Budget unavailable", http.StatusForbidden) }
	if a.Identity == nil || !a.CostManagement || a.DisableCostWrites || a.caller.user == "" {
		deny()
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", 405)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	ns := q.Get("namespace")
	if err != nil || len(q["namespace"]) != 1 || len(q["cluster"]) != 1 || a.Identity.cluster == "" || q.Get("cluster") != a.Identity.cluster ||
		len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 ||
		!(slices.Contains(a.Identity.namespaces, metav1.NamespaceAll) || slices.Contains(a.Identity.namespaces, ns)) {
		deny()
		return
	}
	create := r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*"
	rv := r.Header.Get("If-Match")
	if (create && (len(r.Header.Values("If-Match")) != 0 || len(r.Header.Values("If-None-Match")) != 1)) ||
		(!create && (rv == "" || len(r.Header.Values("If-Match")) != 1 || len(r.Header.Values("If-None-Match")) != 0)) {
		http.Error(w, "Expected a single write precondition", http.StatusPreconditionRequired)
		return
	}
	var body struct {
		Value fields `json:"value"`
	}
	if r.Method == http.MethodPut {
		data, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		problems, err := kjson.UnmarshalStrict(data, &body)
		if readErr != nil || err != nil || len(problems) != 0 || body.Value == nil {
			http.Error(w, "Expected a budget value", http.StatusBadRequest)
			return
		}
	}
	cli := a.Client.Resource(enterpriseBudgets).Namespace(ns)
	var obj *object
	if !create {
		obj, err = cli.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			budgetWriteError(w, err)
			return
		}
	}
	// Re-read grants after consuming the body. Require both the stored and
	// proposed scopes. The apiserver enforces the same version at commit.
	access, err := a.budgetAccess(ctx)
	if err != nil {
		http.Error(w, "Could not load management policies", http.StatusServiceUnavailable)
		return
	}
	if obj != nil {
		old, _ := obj.Object["spec"].(fields)
		if !editable(obj) || !access.canWrite(ns, name, old) {
			deny()
			return
		}
	}
	if r.Method == http.MethodPut && !access.canWrite(ns, name, body.Value) {
		deny()
		return
	}
	if field := invalidBudgetNumber(body.Value); field != "" {
		http.Error(w, "Invalid budget at "+field, http.StatusUnprocessableEntity)
		return
	}
	if obj != nil && rv != obj.GetResourceVersion() {
		http.Error(w, "Refresh before editing", http.StatusConflict)
		return
	}
	switch {
	case create:
		obj = &object{Object: fields{"apiVersion": enterpriseBudgets.GroupVersion().String(), "kind": "EnterpriseAgentgatewayBudget", "spec": body.Value}}
		obj.SetNamespace(ns)
		obj.SetName(name)
		obj.SetLabels(map[string]string{managedBy: uiOwner})
		_, err = cli.Create(ctx, obj, metav1.CreateOptions{FieldManager: uiOwner, FieldValidation: metav1.FieldValidationStrict})
	case r.Method == http.MethodDelete:
		uid := obj.GetUID()
		err = cli.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	default:
		obj.Object["spec"] = body.Value
		_, err = cli.Update(ctx, obj, metav1.UpdateOptions{FieldManager: uiOwner, FieldValidation: metav1.FieldValidationStrict})
	}
	if err != nil {
		budgetWriteError(w, err)
		return
	}
	respond(w, fields{"status": "ok"})
}
