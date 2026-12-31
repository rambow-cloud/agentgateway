package enterprise

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	authn "k8s.io/api/authentication/v1"
	authz "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

const uiOwner = "agentgateway-enterprise-ui"

var kinds = map[string]string{"roles": "RoleBinding", "budgets": "Budget", "policies": "Policy", "access": "RBACPolicy"}

// Legacy writes stay in the installation namespace. Inventory reads may be
// narrowed within the configured OIDC watch scope.
type API struct {
	Operator
	Identity            *Identity
	Directory           *pgxpool.Pool
	Mappings            *pgxpool.Pool
	Usage               *sql.DB
	Quota               *QuotaStore
	caller              subject
	browserSession      bool
	partialGrants       bool
	routeGrants         func() (grants, error)
	Reviews             kubernetes.Interface
	Audience            string
	CostManagement      bool
	DisableCostWrites   bool
	Playground          string
	playgroundTransport http.RoundTripper
}

func gitOps(o *object) bool {
	for _, m := range []map[string]string{o.GetLabels(), o.GetAnnotations()} {
		for key := range m {
			if key == Group+"/gitops" || strings.HasPrefix(key, "argocd.argoproj.io/") || strings.Contains(key, "toolkit.fluxcd.io/") {
				return true
			}
		}
	}
	for _, f := range o.GetManagedFields() {
		if strings.Contains(f.Manager, "argocd") || strings.Contains(f.Manager, "flux") || f.Manager == "kustomize-controller" {
			return true
		}
	}
	return false
}
func editable(o *object) bool {
	return o.GetLabels()[managedBy] == uiOwner && !gitOps(o) && len(o.GetOwnerReferences()) == 0 && o.GetDeletionTimestamp() == nil
}

func granted(p *object, user authn.UserInfo, kind, verb string) bool {
	if p.GetDeletionTimestamp() != nil {
		return false
	}
	subjects, _, _ := unstructured.NestedSlice(p.Object, "spec", "subjects")
	for _, s := range subjects {
		subject, ok := s.(fields)
		if !ok {
			continue
		}
		name := value(subject, "name")
		if (value(subject, "kind") == "User" && user.Username == name) || (value(subject, "kind") == "Group" && slices.Contains(user.Groups, name)) {
			rules, _, _ := unstructured.NestedSlice(p.Object, "spec", "grants")
			for _, raw := range rules {
				grant, ok := raw.(fields)
				if !ok {
					continue
				}
				verbs, _, _ := unstructured.NestedStringSlice(grant, "verbs")
				if value(grant, "resource") == kind && slices.Contains(verbs, verb) {
					return true
				}
			}
		}
	}
	return false
}

// Build the permission check once per request. The UI uses the same checks
// for navigation that the API repeats on each operation.
func (a *API) permissions(ctx context.Context, token string) (string, permissionCheck) {
	if token == "" || len(validation.IsDNS1123Label(a.Namespace)) != 0 {
		return "", nil
	}
	if a.Identity != nil {
		access, err := a.Identity.accessToken(ctx, token)
		if err != nil {
			return "", nil
		}
		sub, err := a.Identity.subjectFor(access)
		if err != nil {
			return "", nil
		}
		return sub.user, a.managementAccess(ctx, sub)
	}
	if a.Audience == "" {
		return "", nil
	}
	review, err := a.Reviews.AuthenticationV1().TokenReviews().Create(ctx, &authn.TokenReview{Spec: authn.TokenReviewSpec{Token: token, Audiences: []string{a.Audience}}}, metav1.CreateOptions{})
	if err != nil || !review.Status.Authenticated || !slices.Contains(review.Status.Audiences, a.Audience) || review.Status.User.Username == "" {
		return "", nil
	}
	user := review.Status.User
	extra := map[string]authz.ExtraValue{}
	for k, v := range user.Extra {
		extra[k] = authz.ExtraValue(v)
	}
	grants, err := a.namespaced(resources["access"]).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", nil
	}
	return user.Username, func(kind, verb, name string) bool {
		if (kind == "roles" || kind == "budgets") && (!a.CostManagement || (a.DisableCostWrites && verb != "get" && verb != "list")) {
			return false
		}
		if (kind == "access" && verb != "list" && verb != "get") || (kind == "budgets" && verb == "update") {
			return false
		}
		if kind == "traffic.policy" {
			return false
		} // the legacy proxy only authorizes its original inventory
		gvr, nativeRead := inventory[kind]
		grant := kind
		if nativeRead {
			grant = "inventory"
			if verb != "list" {
				return false
			}
		} else {
			gvr = resources[kind]
		}
		if !slices.ContainsFunc(grants.Items, func(p object) bool { return granted(&p, user, grant, verb) }) {
			return false
		}
		if verb == "create" {
			name = ""
		}
		sar, err := a.Reviews.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authz.SubjectAccessReview{Spec: authz.SubjectAccessReviewSpec{
			User: user.Username, UID: user.UID, Groups: user.Groups, Extra: extra,
			ResourceAttributes: &authz.ResourceAttributes{Namespace: a.Namespace, Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Name: name, Verb: verb},
		}}, metav1.CreateOptions{})
		return err == nil && sar.Status.Allowed && !sar.Status.Denied
	}
}

func (a API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	timeout := 12 * time.Second
	// A committed key can be returned after the 30s configuration reload wait.
	if a.Identity != nil && a.Identity.directory != nil && r.Method == "PUT" && r.URL.Path == "/api/config/access" {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	authHeaders := r.Header.Values("Authorization")
	var user string
	var allowed permissionCheck
	var raw string
	if len(authHeaders) == 1 {
		if token, ok := strings.CutPrefix(authHeaders[0], "Bearer "); ok && token != "" && !strings.ContainsAny(token, " \t,") {
			raw = token
			user, allowed = a.permissions(ctx, raw)
		}
	} else if a.Identity != nil && len(authHeaders) == 0 {
		session, found := a.Identity.browser.session(w, r)
		if !found {
			return
		}
		user, allowed = session.user, a.managementAccess(ctx, session.subject)
		raw = session.forwardToken
		a.browserSession = true
	}
	if allowed == nil {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost && (r.URL.Path == "/api/playground/chat" || r.URL.Path == "/api/playground/connect" || r.URL.Path == "/api/playground/mcp") {
		a.playground(ctx, w, r, allowed)
		return
	}
	if r.URL.Path == "/api/config/virtual-keys" {
		a.virtualKeyRequest(ctx, w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/inventory/route-stats" {
		a.routeStats(ctx, w, r, allowed)
		return
	}
	if r.URL.Path == "/api/logs/analytics/summary" {
		a.dashboardSummary(ctx, w, r)
		return
	}
	if r.URL.Path == "/api/costs/spend" || r.URL.Path == "/api/costs/spend/export" {
		a.spend(ctx, w, r, r.URL.Path == "/api/costs/spend/export")
		return
	}
	if r.URL.Path == "/api/costs/quota-requests" ||
		strings.HasPrefix(r.URL.Path, "/api/costs/quota-requests/") ||
		strings.HasPrefix(r.URL.Path, "/api/costs/quota-extensions/") {
		a.quotaRequests(ctx, w, r)
		return
	}
	if r.URL.Path == "/api/logs/search" || r.URL.Path == "/api/logs/get" {
		a.traces(ctx, w, r, r.URL.Path == "/api/logs/get")
		return
	}
	if r.URL.Path == "/api/config/access/mappings" {
		a.mappings(ctx, w, r, allowed)
		return
	}
	if r.URL.Path == "/api/config/dimensions" {
		a.dimensionConfig(ctx, w, r)
		return
	}
	if name, found := strings.CutPrefix(r.URL.Path, "/api/config/resources/llm.budget/"); found {
		a.writeBudget(ctx, w, r, name)
		return
	}
	if a.Identity != nil && a.Identity.directory != nil && (r.URL.Path == "/api/config/access" || strings.HasPrefix(r.URL.Path, "/api/config/access/")) {
		a.Identity.directory.serve(ctx, w, r, raw, a.caller.actor.sub)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/config/access/directory" {
		a.directory(ctx, w, r)
		return
	}
	if r.Method == "GET" && a.console(ctx, w, r, user, allowed) {
		return
	}
	if r.URL.Path == "/api/session" && r.Method == "GET" {
		respond(w, fields{"user": user, "namespace": a.Namespace, "permissions": managementPermissions(allowed)})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/"), "/")
	kind := parts[0]
	gvr, ok := resources[kind]
	if !ok || len(parts) > 2 {
		http.NotFound(w, r)
		return
	}
	var name string
	verb := "list"
	if len(parts) == 2 {
		name = parts[1]
		if len(validation.IsDNS1123Label(name)) != 0 {
			http.Error(w, "Invalid local name", http.StatusBadRequest)
			return
		}
		// A role can restrict writes with resourceNames even when list is global.
		if r.Method == "GET" && r.URL.Query().Has("permissions") {
			if !allowed(kind, "list", "") {
				http.Error(w, "Access denied", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fields{"update": allowed(kind, "update", name), "delete": allowed(kind, "delete", name)})
			return
		}
		verb = map[string]string{"GET": "get", "POST": "create", "PUT": "update", "DELETE": "delete"}[r.Method]
	} else if r.Method != http.MethodGet {
		verb = ""
	}
	if verb == "" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	write := verb != "list" && verb != "get"
	if !allowed(kind, verb, name) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	cli := a.namespaced(gvr)
	send := func(data any, err error) {
		if err != nil {
			code := 503
			switch {
			case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
				code = 409
			case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
				code = 400
			case apierrors.IsNotFound(err):
				code = 404
			case apierrors.IsForbidden(err):
				code = 403
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(data)
	}
	project := func(o *object) fields {
		return fields{"generation": o.GetGeneration(), "name": o.GetName(), "resourceVersion": o.GetResourceVersion(), "spec": o.Object["spec"], "status": o.Object["status"], "managed": kind == "access" || !editable(o)}
	}
	if verb == "list" {
		list, err := cli.List(ctx, metav1.ListOptions{})
		if err != nil {
			send(nil, err)
			return
		}
		items := []fields{}
		for i := range list.Items {
			items = append(items, project(&list.Items[i]))
		}
		send(fields{"namespace": a.Namespace, "items": items}, nil)
		return
	}
	var obj *object
	var err error
	if verb != "create" {
		obj, err = cli.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			send(nil, err)
			return
		}
		if !write {
			send(project(obj), nil)
			return
		}
		if !editable(obj) {
			http.Error(w, "Managed externally", http.StatusForbidden)
			return
		}
		rv := obj.GetResourceVersion()
		if r.Header.Get("If-Match") != rv {
			http.Error(w, "Refresh before editing", http.StatusConflict)
			return
		}
		if verb == "delete" {
			uid := obj.GetUID()
			send(fields{"deleted": name}, cli.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv, UID: &uid}}))
			return
		}
	}
	// Accept only spec, and ask apiserver to reject unknown nested fields.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	var body struct {
		Spec fields `json:"spec"`
	}
	if decoder.Decode(&body) != nil || decoder.Decode(&struct{}{}) != io.EOF || body.Spec == nil {
		http.Error(w, "Expected a resource spec", http.StatusBadRequest)
		return
	}
	if kind == "roles" {
		seenKeys := map[string]bool{}
		seenHashes := map[string]bool{}
		subjects, _, _ := unstructured.NestedSlice(body.Spec, "subjects")
		for _, s := range subjects {
			subject, ok := s.(fields)
			if !ok {
				http.Error(w, "Invalid role subject", http.StatusBadRequest)
				return
			}
			keyName := value(subject, "virtualKey")
			keyHash := value(subject, "keyHash")
			if keyName == "" || keyHash == "" {
				http.Error(w, "Virtual key name and digest are required", http.StatusBadRequest)
				return
			}
			if seenKeys[keyName] || seenHashes[keyHash] {
				http.Error(w, "Virtual key names and digests must be unique", http.StatusBadRequest)
				return
			}
			seenKeys[keyName] = true
			seenHashes[keyHash] = true
		}
	}
	if verb == "create" {
		obj = &object{Object: fields{"kind": "EnterpriseAgentgateway" + kinds[kind], "apiVersion": Group + "/" + Version, "spec": body.Spec}}
		obj.SetName(name)
		obj.SetNamespace(a.Namespace)
		obj.SetLabels(map[string]string{managedBy: uiOwner})
		obj, err = cli.Create(ctx, obj, metav1.CreateOptions{FieldManager: uiOwner, FieldValidation: metav1.FieldValidationStrict})
	} else {
		obj.Object["spec"] = body.Spec
		obj, err = cli.Update(ctx, obj, metav1.UpdateOptions{FieldManager: uiOwner, FieldValidation: metav1.FieldValidationStrict})
	}
	if err != nil {
		send(nil, err)
		return
	}
	send(project(obj), nil)
}
