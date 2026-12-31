// Package enterprise reconciles namespaced access and budget resources to
// native AgentgatewayPolicy objects. The stock Gateway API controller owns xDS.
package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	_ "time/tzdata"
)

const Group = "enterprise.agentgateway.dev"
const Version = "v1alpha1"
const manager = "agentgateway-enterprise"
const managedBy = "app.kubernetes.io/managed-by"

type object = unstructured.Unstructured
type fields = map[string]any

func resource(plural string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: Group, Version: Version, Resource: "enterpriseagentgateway" + plural}
}

var resources = map[string]schema.GroupVersionResource{
	"roles": resource("rolebindings"), "access": resource("rbacpolicies"), "budgets": resource("budgets"), "policies": resource("policies"),
}
var native = schema.GroupVersionResource{Group: "agentgateway.dev", Version: "v1alpha1", Resource: "agentgatewaypolicies"}
var secrets = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

type Operator struct {
	Client    dynamic.Interface
	Namespace string
}

func (o Operator) namespaced(r schema.GroupVersionResource) dynamic.ResourceInterface {
	return o.Client.Resource(r).Namespace(o.Namespace)
}

// The namespace is the unit of reconciliation. Coalesce related watch events
// and retry transient failures without publishing a partial credential set.
func (o Operator) Run(ctx context.Context) error {
	if len(validation.IsDNS1123Label(o.Namespace)) != 0 {
		return errors.New("invalid operator namespace")
	}
	return o.watch(ctx, o.reconcile, resources["policies"], resources["roles"], resources["budgets"], native)
}

func (o Operator) watch(ctx context.Context, reconcile func(context.Context) error, watched ...schema.GroupVersionResource) error {
	f := dynamicinformer.NewFilteredDynamicSharedInformerFactory(o.Client, 0, o.Namespace, nil)
	return watchResources(ctx, f, o.Namespace, reconcile, watched...)
}

func watchResources(ctx context.Context, f dynamicinformer.DynamicSharedInformerFactory, scope string, reconcile func(context.Context) error, watched ...schema.GroupVersionResource) error {
	informers := make([]cache.SharedIndexInformer, 0, len(watched))
	for _, gvr := range watched {
		informers = append(informers, f.ForResource(gvr).Informer())
	}
	return watchInformers(ctx, scope, reconcile, informers...)
}

// Informers can have different scopes and field selectors. Reconcile only
// after all initial lists are complete, including any named ConfigMap.
func watchInformers(ctx context.Context, scope string, reconcile func(context.Context) error, informers ...cache.SharedIndexInformer) error {
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer q.ShutDown()
	enqueue := func(any) { q.Add(scope) }
	var synced []cache.InformerSynced
	for _, informer := range informers {
		_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, v any) { enqueue(v) }, DeleteFunc: enqueue})
		if err != nil {
			return err
		}
		synced = append(synced, informer.HasSynced)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, informer := range informers {
		wg.Go(func() { informer.RunWithContext(ctx) })
	}
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return ctx.Err()
	}
	go func() { <-ctx.Done(); q.ShutDown() }()
	enqueue(nil)
	for {
		key, done := q.Get()
		if done {
			return nil
		}
		err := reconcile(ctx)
		if err != nil {
			slog.Error("enterprise reconciliation failed", "namespace", scope, "error", err)
			q.AddRateLimited(key)
		} else {
			q.Forget(key)
			// Repair drift without granting permission to list all namespace secrets.
			q.AddAfter(key, 30*time.Second)
		}
		q.Done(key)
	}
}
func (o Operator) reconcile(ctx context.Context) error {
	list, err := o.namespaced(resources["policies"]).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var failures []error
	for i := range list.Items {
		p := &list.Items[i]
		if p.GetDeletionTimestamp() != nil {
			continue
		}
		if err := o.syncPolicy(ctx, p); err != nil {
			failures = append(failures, fmt.Errorf("policy %s: %w", p.GetName(), err))
		}
	}
	return errors.Join(failures...)
}
func value(obj fields, path ...string) string {
	v, _, _ := unstructured.NestedString(obj, path...)
	return v
}
func (o Operator) reference(ctx context.Context, kind, name string) (*object, error) {
	if len(validation.IsDNS1123Label(name)) != 0 {
		return nil, nil
	}
	r, err := o.namespaced(resources[kind]).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (r != nil && r.GetDeletionTimestamp() != nil) {
		return nil, nil
	}
	return r, err
}
func (o Operator) credentials(ctx context.Context, p *object) (fields, string, string, error) {
	spec, ok := p.Object["spec"].(fields)
	if !ok {
		return fields{}, "", "InvalidPolicy", nil
	}
	binding, err := o.reference(ctx, "roles", value(spec, "roleBindingRef"))
	if err != nil {
		return nil, "", "", err
	}
	if binding == nil {
		return fields{}, "", "MissingRoleBinding", nil
	}
	roles, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "roles")
	if !slices.Contains(roles, value(spec, "role")) {
		return fields{}, "", "RoleNotGranted", nil
	}
	claims := fields{"namespace": o.Namespace, "route": p.GetName()}
	// Detached policies use a dedicated dimension over agwNative.user.
	// Keep the original user attribution without creating a second debit.
	ref := value(spec, "budgetRef")
	migrated := ref == "" && p.GetAnnotations()[Group+"/monthly-user"] == "true"
	personal := migrated
	if ref != "" {
		budget, err := o.reference(ctx, "budgets", ref)
		if err != nil {
			return nil, "", "", err
		}
		if budget == nil {
			return fields{}, "", "MissingBudget", nil
		}
		b, ok := budget.Object["spec"].(fields)
		if !ok {
			return fields{}, "", "InvalidBudget", nil
		}
		zone := value(b, "window", "timeZone")
		if _, err := time.LoadLocation(zone); err != nil || zone == "Local" {
			return fields{}, "", "InvalidBudget", nil
		}
		personal = value(b, "scope") == "User"
		claims["budget"] = fields{"name": ref, "limit": b["limit"], "reserve": b["reserve"], "timeZone": zone, "onBudgetExceeded": b["onBudgetExceeded"]}
	}
	data := fields{}
	subjects, _, _ := unstructured.NestedSlice(binding.Object, "spec", "subjects")
	// Bind the authorization rule to this exact credential set and budget.
	// A different auth policy with the same role must not silently stand in.
	encoded, err := json.Marshal([]any{p.GetUID(), spec, subjects, claims, personal})
	if err != nil {
		return nil, "", "", err
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(encoded))
	hashes := map[string]bool{}
	for _, raw := range subjects {
		s, ok := raw.(fields)
		if !ok {
			return fields{}, "", "InvalidRoleBinding", nil
		}
		name, digest := value(s, "virtualKey"), value(s, "keyHash")
		if name == "" || digest == "" {
			return fields{}, "", "InvalidRoleBinding", nil
		}
		if hashes[digest] || data[name] != nil {
			return fields{}, "", "DuplicateKey", nil
		}
		hashes[digest] = true
		assignment := claims
		if personal {
			user := value(s, "user")
			if user == "" {
				return fields{}, "", "MissingBudgetUser", nil
			}
			assignment = maps.Clone(claims)
			assignment["user"] = user
		}
		meta := fields{"agwBinding": revision, "virtualKey": name, "role": spec["role"], "agwNative": assignment}
		entry, err := json.Marshal(fields{"keyHash": digest, "metadata": meta})
		if err != nil {
			return nil, "", "", err
		}
		data[name] = base64.StdEncoding.EncodeToString(entry)
	}
	if len(data) == 0 {
		return fields{}, "", "EmptyBinding", nil
	}
	return data, revision, "", nil
}

func owned(child, parent *object) bool {
	return metav1.IsControlledBy(child, parent) && child.GetLabels()[managedBy] == manager && !gitOps(child) && child.GetDeletionTimestamp() == nil
}

func (o Operator) child(ctx context.Context, p *object, gvr schema.GroupVersionResource, kind, field string, desired fields) (*object, error) {
	cli := o.namespaced(gvr)
	name := "agw-access-" + p.GetName()
	child, err := cli.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		child = &object{Object: fields{"apiVersion": gvr.GroupVersion().String(), "kind": kind, field: desired}}
		child.SetName(name)
		child.SetNamespace(o.Namespace)
		child.SetLabels(map[string]string{managedBy: manager})
		ref := metav1.NewControllerRef(p, p.GroupVersionKind())
		ref.BlockOwnerDeletion = nil
		child.SetOwnerReferences([]metav1.OwnerReference{*ref})
		return cli.Create(ctx, child, metav1.CreateOptions{FieldManager: manager})
	}
	if err != nil {
		return nil, err
	}
	if !owned(child, p) {
		return nil, errors.New("refusing to adopt unmanaged object")
	}
	current := child.Object[field]
	if reflect.DeepEqual(current, desired) || (current == nil && len(desired) == 0) {
		return child, nil
	}
	child.Object[field] = desired
	return cli.Update(ctx, child, metav1.UpdateOptions{FieldManager: manager})
}

func (o Operator) syncPolicy(ctx context.Context, p *object) error {
	if len(validation.IsDNS1123Subdomain(p.GetName())) != 0 || len(p.GetName()) > 240 {
		return o.condition(ctx, p, "InvalidTarget", false)
	}
	// Never change a credential used by an externally managed policy.
	existing, err := o.namespaced(native).Get(ctx, "agw-access-"+p.GetName(), metav1.GetOptions{})
	if err == nil && !owned(existing, p) {
		return o.condition(ctx, p, "PolicyConflict", false)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	data, revision, reason, err := o.credentials(ctx, p)
	if err != nil {
		return err
	}
	secret, credentialErr := o.child(ctx, p, secrets, "Secret", "data", data)
	// A failed secret rotation must revoke the old allow policy independently.
	if credentialErr != nil {
		reason = "CredentialConflict"
	}
	// A missing binding, budget or role revokes access. Keep the target protected.
	expression := "false"
	if reason == "" {
		expression = fmt.Sprintf("apiKey.role == %q && apiKey.agwBinding == %q && apiKey.agwNative.namespace == %q && apiKey.agwNative.route == %q", value(p.Object, "spec", "role"), revision, o.Namespace, p.GetName())
	}
	spec := fields{
		"targetRefs": []any{fields{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": p.GetName()}},
		"traffic": fields{

			"authorization": fields{"action": "Require", "policy": fields{"matchExpressions": []any{expression}}},
		},
	}
	if credentialErr == nil {
		spec["traffic"].(fields)["apiKeyAuthentication"] = fields{"mode": "Strict", "secretRef": fields{"name": secret.GetName()}}
	}
	policy, err := o.child(ctx, p, native, "AgentgatewayPolicy", "spec", spec)
	if err != nil {
		return errors.Join(err, o.condition(ctx, p, "PolicyConflict", false))
	}
	if reason != "" {
		return errors.Join(credentialErr, o.condition(ctx, p, reason, false))
	}
	ancestors, _, _ := unstructured.NestedSlice(policy.Object, "status", "ancestors")
	ready := true
	found := false
	for _, a := range ancestors {
		ancestor, ok := a.(fields)
		if !ok || value(ancestor, "controllerName") != "agentgateway.dev/agentgateway" {
			continue
		}
		found = true
		attached, accepted := false, false
		conditions, _, _ := unstructured.NestedSlice(ancestor, "conditions")
		for _, c := range conditions {
			condition, ok := c.(fields)
			if !ok || condition["observedGeneration"] != policy.GetGeneration() || condition["status"] != "True" {
				continue
			}
			switch value(condition, "type") {
			case "Attached":
				attached = true
			case "Accepted":
				accepted = value(condition, "reason") == "Valid"
			}
		}
		ready = ready && attached && accepted
	}
	if ready && found {
		return o.condition(ctx, p, "Attached", true)
	}
	return o.condition(ctx, p, "AwaitingAttachment", false)
}
func (o Operator) condition(ctx context.Context, p *object, reason string, ok bool) error {
	status := "False"
	if ok {
		status = "True"
	}
	old, _, _ := unstructured.NestedSlice(p.Object, "status", "conditions")
	if len(old) == 1 {
		if prev, valid := old[0].(fields); valid && prev["observedGeneration"] == p.GetGeneration() && prev["reason"] == reason && prev["status"] == status {
			return nil
		}
	}
	p.Object["status"] = fields{"conditions": []any{fields{"type": "Ready", "status": status, "reason": reason, "message": reason, "observedGeneration": p.GetGeneration(), "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}}
	_, err := o.namespaced(resources["policies"]).UpdateStatus(ctx, p, metav1.UpdateOptions{FieldManager: manager})
	return err
}
