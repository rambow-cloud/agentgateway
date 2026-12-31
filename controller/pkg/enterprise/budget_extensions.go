package enterprise

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	network "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/agentgateway/agentgateway/controller/pkg/budgets/extensions"
)

var enterpriseParameters = enterprisePolicies.GroupVersion().WithResource("enterpriseagentgatewayparameters")

const extensionManager = "agentgateway-budget-extensions"

type ExtensionController struct {
	Operator
	ControllerName string
	Filter         func(any) bool
	Templates      *extensions.Templates
	applied        atomic.Pointer[map[types.UID]int64]
}

func (c *ExtensionController) Start(ctx context.Context) error {
	factory := dynamicinformer.NewDynamicSharedInformerFactory(c.Client, 0)
	gateways := inventory["traffic.gateway"]
	read := func(gvr schema.GroupVersionResource) []*object {
		var out []*object
		for _, v := range factory.ForResource(gvr).Informer().GetStore().List() {
			if gvr == gatewayClasses || c.Filter == nil || c.Filter(v) {
				out = append(out, v.(*object))
			}
		}
		return out
	}
	return watchResources(ctx, factory, extensionManager, func(ctx context.Context) error {
		classes := read(gatewayClasses)
		active := sets.New[string]()
		for _, gw := range managedGateways(c.ControllerName, classes, read(gateways)) {
			active.Insert(value(gw.Object, "spec", "gatewayClassName"))
		}
		parameters := read(enterpriseParameters)
		applied := map[types.UID]int64{}
		var failures []error
		for _, class := range classes {
			if !active.Has(class.GetName()) {
				continue
			}
			params, err := classParameters(class, parameters)
			if err == nil {
				var plan extensions.Plan
				plan, err = c.Templates.Render(class, params)
				if err == nil {
					err = c.applyClass(ctx, class, plan)
					if err == nil && plan.CountersConfigured {
						applied[class.GetUID()] = class.GetGeneration()
					}
				}
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("GatewayClass %s: %w", class.GetName(), err))
			}
		}
		c.applied.Store(&applied)
		return errors.Join(failures...)
	}, gatewayClasses, gateways, enterpriseParameters)
}

// A single accepted RateLimitConfig is shared by all RLS replicas. Only
// report enforcement when every targeted class has a configured service.
func (c *ExtensionController) markUnavailable(input budgetInputs, index budgetIndex) {
	applied := c.applied.Load()
	configured := sets.New[string]()
	if applied != nil {
		for _, class := range input.classes {
			if generation, ok := (*applied)[class.GetUID()]; ok && generation == class.GetGeneration() {
				configured.Insert(class.GetName())
			}
		}
	}
	ready := sets.New[types.NamespacedName]()
	for _, gw := range input.gateways {
		if configured.Has(value(gw.Object, "spec", "gatewayClassName")) {
			ready.Insert(identityOf(gw))
		}
	}
	for _, policy := range index.policies {
		policy.rlsUnavailable = !ready.IsSuperset(policy.gateways)
	}
}

func classParameters(class *object, params []*object) (*object, error) {
	ref := func(field string) string { return value(class.Object, "spec", "parametersRef", field) }
	if ref("group") != enterpriseParameters.Group {
		return nil, nil
	}
	if ref("kind") == "EnterpriseAgentgatewayParameters" {
		for _, p := range params {
			if p.GetDeletionTimestamp() == nil && p.GetName() == ref("name") && p.GetNamespace() == ref("namespace") {
				return p, nil
			}
		}
	}
	return nil, errors.New("class parameters unavailable")
}

// Only explicit configuration retires components. A missing Gateway or
// temporarily inaccessible parameters must not erase Redis counters.
func (c *ExtensionController) applyClass(ctx context.Context, class *object, desired extensions.Plan) error {
	all, err := c.Templates.Render(class, nil)
	if err != nil {
		return err
	}
	id := extensions.Suffix(class.GetName())
	owner := metav1.NewControllerRef(class, class.GroupVersionKind())
	owner.BlockOwnerDeletion = nil
	cache, identity := "", ""
	if len(desired.RedisAuth) > 0 {
		// Operator-provided credentials are read-only. Refuse to redirect
		// generated keys or retire a working cache on a broken reference.
		name := desired.RedisAuth[0].Name
		auth, err := c.namespaced(secrets).Get(ctx, name, metav1.GetOptions{})
		if err != nil || auth.GetDeletionTimestamp() != nil || auth.GetLabels()[extensions.ManagedLabel] == "true" || name == all.Identity || name == all.Password {
			return errors.New("Redis credential unavailable")
		}
		for _, ref := range desired.RedisAuth {
			if value(auth.Object, "data", ref.Key) == "" {
				return errors.New("Redis credential key unavailable")
			}
		}
		cache = auth.GetResourceVersion()
	}
	for _, name := range []string{desired.Password, desired.Identity} {
		if name == "" {
			continue
		}
		secret := &core.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: c.Namespace, OwnerReferences: []metav1.OwnerReference{*owner},
			Labels: map[string]string{extensions.ClassLabel: id, extensions.ManagedLabel: "true"},
		}}
		rv, err := c.ensureCredential(ctx, class, secret, name == desired.Identity)
		if err != nil {
			return err
		}
		if name == desired.Identity {
			identity = rv
		} else {
			cache = rv
		}
	}
	keep := sets.New(desired.Password, desired.Identity)
	for _, resource := range desired.Objects {
		name := resource.GetName()
		keep.Insert(name)
		if d, ok := resource.(*appsv1.Deployment); ok {
			annotations := maps.Clone(d.Spec.Template.Annotations)
			if annotations == nil {
				annotations = map[string]string{}
			}
			if cache != "" {
				annotations[extensions.ManagedLabel+"-cache"] = cache
			}
			if d.Labels["app"] == "rate-limiter" {
				annotations[extensions.ManagedLabel+"-identity"] = identity
			}
			d.Spec.Template.Annotations = annotations
		}
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(resource)
		if err != nil {
			return errors.New("invalid extension workload")
		}
		delete(raw, "status")
		obj := &object{Object: raw}
		cli := c.namespaced(extensionResources[obj.GetKind()])
		existing, err := cli.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			_, err = cli.Create(ctx, obj, metav1.CreateOptions{FieldManager: extensionManager})
		case err == nil && !extensionOwned(existing, class):
			return fmt.Errorf("extension %s %s is not managed by this class", obj.GetKind(), name)
		case err == nil:
			// Apply can preserve old env entries and ports owned by an earlier
			// Create. Replace them with the fetched UID and resourceVersion.
			if obj.GetKind() == "Service" {
				// Preserve the IP allocation and other API-assigned fields.
				spec, ok := existing.Object["spec"].(fields)
				desiredSpec, okDesired := raw["spec"].(fields)
				if !ok || !okDesired {
					return fmt.Errorf("invalid Service spec for %s", name)
				}
				spec["ports"], spec["selector"] = desiredSpec["ports"], desiredSpec["selector"]
			} else {
				existing.Object["spec"] = raw["spec"]
			}
			labels := existing.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["app"] = obj.GetLabels()["app"]
			existing.SetLabels(labels)
			_, err = cli.Update(ctx, existing, metav1.UpdateOptions{FieldManager: extensionManager})
		}
		if err != nil {
			return fmt.Errorf("cannot reconcile %s %s", obj.GetKind(), name)
		}
	}
	// Wait for all desired writes to succeed before removing obsolete resources.
	retire := func(kind, name string) error {
		if keep.Has(name) {
			return nil
		}
		cli := c.namespaced(extensionResources[kind])
		old, err := cli.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && !extensionOwned(old, class) {
			return nil
		}
		if err == nil {
			uid, rv := old.GetUID(), old.GetResourceVersion()
			err = cli.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("cannot remove %s %s", kind, name)
		}
		return nil
	}
	for _, res := range all.Objects {
		if err := retire(res.GetObjectKind().GroupVersionKind().Kind, res.GetName()); err != nil {
			return err
		}
	}
	return errors.Join(retire("Secret", all.Password), retire("Secret", all.Identity))
}

var extensionResources = map[string]schema.GroupVersionResource{
	"Secret": secrets, "Service": core.SchemeGroupVersion.WithResource("services"),
	"Deployment":    appsv1.SchemeGroupVersion.WithResource("deployments"),
	"NetworkPolicy": network.SchemeGroupVersion.WithResource("networkpolicies"),
}

func extensionOwned(obj, class *object) bool {
	labels := obj.GetLabels()
	return obj.GetDeletionTimestamp() == nil && !gitOps(obj) && metav1.IsControlledBy(obj, class) &&
		labels[extensions.ClassLabel] == extensions.Suffix(class.GetName()) && labels[extensions.ManagedLabel] == "true"
}

func (c *ExtensionController) ensureCredential(ctx context.Context, class *object, secret *core.Secret, identity bool) (string, error) {
	cli := c.namespaced(secrets)
	existing, err := cli.Get(ctx, secret.Name, metav1.GetOptions{})
	create := apierrors.IsNotFound(err)
	host := extensions.Host(class.GetName(), c.Namespace)
	failure := fmt.Errorf("cannot reconcile Secret %s", secret.Name)
	if !create {
		var current core.Secret
		if err != nil || !extensionOwned(existing, class) || runtime.DefaultUnstructuredConverter.FromUnstructured(existing.Object, &current) != nil {
			return "", failure
		}
		if identity && extensions.ValidIdentity(current.Data, host, time.Now().Add(7*24*time.Hour)) || !identity && len(current.Data["password"]) >= 32 {
			return existing.GetResourceVersion(), nil
		}
		secret = &current
	}
	if identity {
		secret.Data, err = extensions.NewIdentity(host)
		if err != nil {
			return "", failure
		}
	} else {
		secret.Data = map[string][]byte{"password": []byte(rand.Text() + rand.Text())}
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(secret)
	if err != nil {
		return "", failure
	}
	if create {
		existing, err = cli.Create(ctx, &object{Object: raw}, metav1.CreateOptions{FieldManager: extensionManager})
	} else {
		existing, err = cli.Update(ctx, &object{Object: raw}, metav1.UpdateOptions{FieldManager: extensionManager})
	}
	if err != nil {
		return "", failure
	}
	return existing.GetResourceVersion(), nil
}
