package deployer

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"

	"istio.io/istio/pkg/kube/kclient"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
	"github.com/agentgateway/agentgateway/controller/pkg/common"
)

const managedDatabase = "agentgateway.dev/managed-database"

type DatabaseSettings struct {
	Backend, SecretName, SecretKey string
	MaxConnections                 *uint32
}

type proxyDatabase struct {
	DatabaseSettings
	namespace      string
	source, copies kclient.Client[*corev1.Secret]
	kube           kubernetes.Interface
}

func watchDatabase(cli apiclient.Client, inputs *Inputs, copies kclient.Client[*corev1.Secret]) *proxyDatabase {
	if inputs == nil {
		return nil
	}
	cp := inputs.ControlPlane
	d := &proxyDatabase{DatabaseSettings: cp.Database, namespace: cp.ControlPlaneNs, copies: copies, kube: cli.Kube()}
	if d.SecretName != "" && d.namespace != "" {
		d.source = kclient.NewFiltered[*corev1.Secret](cli, kclient.Filter{
			Namespace: d.namespace, FieldSelector: fields.OneTermEqualSelector("metadata.name", d.SecretName).String(),
		})
	}
	return d
}

func ownedDatabase(secret *corev1.Secret, gw *gwv1.Gateway) bool {
	if secret == nil || secret.Annotations[managedDatabase] != "true" || secret.Type != corev1.SecretTypeOpaque || len(secret.OwnerReferences) != 1 || gw.UID == "" {
		return false
	}
	ref := metav1.GetControllerOf(secret)
	want := sessionKeyOwnerReference(gw)
	return ref != nil && ref.APIVersion == want.APIVersion && ref.Kind == want.Kind && ref.Name == want.Name && ref.UID == want.UID
}

// Reconcile only the selected key. Never include API error bodies in Gateway status:
// admission and validation errors can contain parts of the submitted Secret.
func (d *proxyDatabase) sync(ctx context.Context, gw *gwv1.Gateway, name string) (string, error) {
	secrets := d.kube.CoreV1().Secrets(gw.Namespace)
	failure := func(action string) error {
		return fmt.Errorf("%w: cannot %s budget database Secret %s/%s", ErrResourceUnavailable, action, gw.Namespace, name)
	}
	var url []byte
	if d.source != nil {
		if gw.Namespace == d.namespace && name == d.SecretName {
			return "", failure("replace source")
		}
		if !d.source.HasSynced() {
			return "", failure("sync source for")
		}
		if src := d.source.Get(d.SecretName, d.namespace); src != nil {
			url = src.Data[d.SecretKey]
		}
	} else if d.SecretName != "" || d.Backend == "postgres" {
		return "", failure("locate source for")
	} else if !ownedDatabase(d.copies.Get(name, gw.Namespace), gw) {
		return "", nil
	}

	dst, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return "", failure("read")
	}
	if err == nil && !ownedDatabase(dst, gw) {
		return "", failure("adopt")
	}
	if len(url) == 0 {
		if err == nil {
			pre := &metav1.Preconditions{UID: &dst.UID, ResourceVersion: &dst.ResourceVersion}
			if err := secrets.Delete(ctx, name, metav1.DeleteOptions{Preconditions: pre}); err != nil && !apierrors.IsNotFound(err) {
				return "", failure("remove")
			}
		}
		return "missing", nil
	}

	data := map[string][]byte{"url": url}
	if apierrors.IsNotFound(err) {
		dst, err = secrets.Create(ctx, &corev1.Secret{
			Name: name, Namespace: gw.Namespace, Type: corev1.SecretTypeOpaque,
			OwnerReferences: []metav1.OwnerReference{sessionKeyOwnerReference(gw)},
			Annotations:     map[string]string{managedDatabase: "true"}, Data: data,
		}, metav1.CreateOptions{})
	} else if len(dst.Data) != 1 || !bytes.Equal(dst.Data["url"], url) {
		dst.Data = data
		dst, err = secrets.Update(ctx, dst, metav1.UpdateOptions{})
	}
	if err != nil || dst.DeletionTimestamp != nil {
		return "", failure("synchronize")
	}
	return string(dst.UID) + "/" + dst.ResourceVersion, nil
}

// Apply after overlays so only the installation can select the database.
func (d *proxyDatabase) apply(ctx context.Context, gw *gwv1.Gateway, rendered []common.KubeObject) error {
	if d == nil {
		return nil
	}
	var proxies []*corev1.Container
	for _, obj := range rendered {
		var pod *corev1.PodSpec
		switch workload := obj.(type) {
		case *appsv1.Deployment:
			pod = &workload.Spec.Template.Spec
		case *appsv1.DaemonSet:
			pod = &workload.Spec.Template.Spec
		default:
			continue
		}
		for i := range pod.Containers {
			if pod.Containers[i].Name == "agentgateway" {
				proxies = append(proxies, &pod.Containers[i])
			}
		}
	}
	if len(proxies) == 0 {
		return nil
	}
	name := gw.Name + "-agw-database"
	version, err := d.sync(ctx, gw, name)
	if err != nil || d.Backend == "" {
		return err
	}
	// An explicit env value also wins over envFrom after switching back to rls.
	env := []corev1.EnvVar{{Name: "BUDGET_BACKEND", Value: d.Backend}}
	if d.source != nil {
		env = append(env, corev1.EnvVar{Name: "DATABASE_URL", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "url",
		}}})
		if d.MaxConnections != nil {
			env = append(env, corev1.EnvVar{Name: "DATABASE_MAX_CONNECTIONS", Value: strconv.FormatUint(uint64(*d.MaxConnections), 10)})
		}
		AddKeyChecksum(rendered, "checksum/database", version)
	}
	for _, proxy := range proxies {
		proxy.Env = slices.DeleteFunc(proxy.Env, func(v corev1.EnvVar) bool {
			return v.Name == "BUDGET_BACKEND" || d.source != nil && (v.Name == "DATABASE_URL" || v.Name == "DATABASE_MAX_CONNECTIONS")
		})
		proxy.Env = append(proxy.Env, env...)
	}
	return nil
}
