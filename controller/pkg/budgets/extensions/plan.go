// Package extensions renders the shared budget services for one GatewayClass.
package extensions

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	network "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/agentgateway/agentgateway/controller/pkg/common"
)

const (
	ClassLabel   = "enterprise.agentgateway.dev/extension-class"
	ManagedLabel = "enterprise.agentgateway.dev/budget-extension"
)

type Templates struct {
	namespace      string
	cache, limiter []common.KubeObject
}

func Load(files fs.FS, namespace string) (*Templates, error) {
	t := &Templates{namespace: namespace}
	for name, objects := range map[string]*[]common.KubeObject{"cache.yaml": &t.cache, "limiter.yaml": &t.limiter} {
		file, err := files.Open(name)
		if err != nil {
			return nil, err
		}
		expected := map[string]bool{"Deployment": true, "Service": true}
		prefix := "rate-limiter"
		if name == "cache.yaml" {
			expected["NetworkPolicy"] = true
			prefix = "ext-cache"
		}
		defer file.Close()
		decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
		for {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err == io.EOF {
				break
			} else if err != nil {
				return nil, err
			}
			item, _, err := scheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
			if err != nil {
				return nil, err
			}
			obj, ok := item.(common.KubeObject)
			kind := item.GetObjectKind().GroupVersionKind().Kind
			if !ok || obj.GetNamespace() != namespace || obj.GetName() != prefix || !expected[kind] || !validTemplate(obj) {
				return nil, fmt.Errorf("invalid %s template in %s", kind, name)
			}
			delete(expected, kind)
			*objects = append(*objects, obj)
		}
		if len(expected) != 0 {
			return nil, fmt.Errorf("incomplete %s", name)
		}
	}
	return t, nil
}

// Reject damaged mounted files before reconciling any class.
func validTemplate(obj common.KubeObject) bool {
	switch r := obj.(type) {
	case *corev1.Service:
		return r.Spec.Selector["app"] == r.Name && len(r.Spec.Ports) > 0
	case *network.NetworkPolicy:
		rules := r.Spec.Ingress
		return r.Spec.PodSelector.MatchLabels["app"] == r.Name && len(rules) == 1 && len(rules[0].From) == 1 &&
			rules[0].From[0].PodSelector != nil && rules[0].From[0].PodSelector.MatchLabels["app"] == "rate-limiter"
	case *appsv1.Deployment:
		pod := r.Spec.Template.Spec
		if r.Spec.Selector == nil || r.Spec.Selector.MatchLabels["app"] != r.Name || r.Spec.Template.Labels["app"] != r.Name || len(pod.Containers) != 1 {
			return false
		}
		password, local := false, false
		for _, env := range pod.Containers[0].Env {
			switch env.Name {
			case "REDIS_PASSWORD":
				if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil || env.ValueFrom.SecretKeyRef.Name != "ext-cache-password" {
					return false
				}
				password = true
			case "REDIS_URL":
				if !strings.HasPrefix(env.Value, "ext-cache:") {
					return false
				}
				local = true
			case "REDIS_USER", "REDIS_CA_CERT":
				return false
			case "REDIS_DB":
				if env.Value != "0" {
					return false
				}
			}
		}
		if !password || local != (r.Name == "rate-limiter") {
			return false
		}
		found := false
		for _, v := range pod.Volumes {
			if v.Name != "identity" {
				continue
			}
			if found || v.Secret == nil || v.Secret.SecretName != "rate-limiter-identity" {
				return false
			}
			found = true
		}
		return found == (r.Name == "rate-limiter")
	}
	return false
}

type Plan struct {
	CountersConfigured bool
	Objects            []common.KubeObject
	// The controller creates independent credentials for each class.
	Identity, Password string
	RedisAuth          []corev1.SecretKeySelector
}

// Keep normal class names recognizable. Long names and dotted names need
// a stable DNS label for the Service and for matching the Redis NetworkPolicy.
func Suffix(name string) string {
	// Reserve the encoded namespace even for literal names that look encoded.
	const prefix = "agw-h-"
	if len(name) <= 50 && !strings.HasPrefix(name, prefix) && len(validation.IsDNS1123Label(name)) == 0 {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return fmt.Sprintf("%s%x", prefix, digest[:20])
}

type component struct {
	Enabled   *bool
	Resources *corev1.ResourceRequirements
}
type selection struct {
	Ratelimiter, Extauth component
	ExtCache             struct {
		component
		Redis *struct{ URL, DB string }
		Auth  *struct{ SecretName, PasswordKey, UsernameKey string }
	}
}

func selected(flag *bool, fallback bool) bool {
	if flag == nil {
		return fallback
	}
	return *flag
}

func (t *Templates) Render(class *unstructured.Unstructured, params *unstructured.Unstructured) (Plan, error) {
	var cfg selection
	var shared map[string]any
	if params != nil {
		var err error
		shared, _, err = unstructured.NestedMap(params.Object, "spec", "sharedExtensions")
		if err != nil {
			return Plan{}, errors.New("invalid sharedExtensions")
		}
		raw, err := json.Marshal(shared)
		if err != nil || json.Unmarshal(raw, &cfg) != nil {
			return Plan{}, errors.New("invalid sharedExtensions")
		}
		if params.GetNamespace() != t.namespace && (cfg.ExtCache.Auth != nil || cfg.ExtCache.Redis != nil) {
			return Plan{}, errors.New("Redis credentials and endpoints require controller namespace parameters")
		}
	}
	id := Suffix(class.GetName())
	owner := metav1.NewControllerRef(class, class.GroupVersionKind())
	owner.BlockOwnerDeletion = nil
	cache := cfg.ExtCache
	useCache := selected(cache.Enabled, shared == nil || selected(cfg.Ratelimiter.Enabled, false) || selected(cfg.Extauth.Enabled, false))
	useLimiter := selected(cfg.Ratelimiter.Enabled, true)
	if cache.Redis != nil {
		host, port, err := net.SplitHostPort(cache.Redis.URL)
		n, e := strconv.ParseUint(port, 10, 16)
		_, d := strconv.ParseUint(cmp.Or(cache.Redis.DB, "0"), 10, 31)
		if err != nil || host == "" || strings.ContainsAny(host, "@/?# \r\n") || e != nil || n == 0 || d != nil {
			return Plan{}, errors.New("invalid external Redis address or db")
		}
		useCache = false
	} else if cache.Auth != nil && cache.Auth.UsernameKey != "" {
		return Plan{}, errors.New("bundled Redis requires password-only authentication")
	}
	plan := Plan{CountersConfigured: useLimiter && (useCache || cache.Redis != nil)}
	add := func(templates []common.KubeObject, resources *corev1.ResourceRequirements) error {
		for _, base := range templates {
			obj := base.DeepCopyObject().(common.KubeObject)
			obj.SetName(obj.GetName() + "-" + id)
			obj.SetOwnerReferences([]metav1.OwnerReference{*owner})
			obj.SetLabels(map[string]string{"app": base.GetName(), ClassLabel: id, ManagedLabel: "true"})
			switch res := obj.(type) {
			case *corev1.Service:
				res.Spec.Selector[ClassLabel] = id
				res.Spec.Selector["app"] = res.Name
			case *network.NetworkPolicy:
				res.Spec.PodSelector.MatchLabels[ClassLabel] = id
				res.Spec.PodSelector.MatchLabels["app"] = res.Name
				res.Spec.Ingress[0].From[0].PodSelector.MatchLabels["app"] = "rate-limiter-" + id
				res.Spec.Ingress[0].From[0].PodSelector.MatchLabels[ClassLabel] = id
			case *appsv1.Deployment:
				// Manual services select app=<base>. Never join those pools during cutover.
				res.Spec.Selector.MatchLabels["app"] = res.Name
				res.Spec.Template.Labels["app"] = res.Name
				res.Spec.Selector.MatchLabels[ClassLabel] = id
				res.Spec.Template.Labels[ClassLabel] = id
				pod := &res.Spec.Template.Spec
				container := &pod.Containers[0]
				if resources != nil {
					container.Resources = *resources.DeepCopy()
				}
				for _, volume := range pod.Volumes {
					if volume.Name == "identity" {
						plan.Identity = "rate-limiter-identity-" + id
						volume.Secret.SecretName = plan.Identity
					}
				}
				if err := plan.redis(container, id, cfg); err != nil {
					return err
				}
			default:
				return errors.New("unexpected extension resource")
			}
			plan.Objects = append(plan.Objects, obj)
		}
		return nil
	}
	if useCache {
		if err := add(t.cache, cache.Resources); err != nil {
			return Plan{}, err
		}
	}
	if useLimiter {
		if err := add(t.limiter, cfg.Ratelimiter.Resources); err != nil {
			return Plan{}, err
		}
	}
	return plan, nil
}

func (p *Plan) redis(container *corev1.Container, id string, cfg selection) error {
	external, auth := cfg.ExtCache.Redis, cfg.ExtCache.Auth
	env := container.Env[:0]
	for _, v := range container.Env {
		switch v.Name {
		case "REDIS_URL":
			if external != nil {
				v.Value = external.URL
			} else if port, ok := strings.CutPrefix(v.Value, "ext-cache:"); ok {
				v.Value = "ext-cache-" + id + ":" + port
			}
		case "REDIS_DB":
			if external != nil {
				v.Value = cmp.Or(external.DB, "0")
			}
		case "REDIS_PASSWORD":
			if auth != nil || external != nil {
				continue
			}
			p.Password = "ext-cache-password-" + id
			v.ValueFrom.SecretKeyRef.Name = p.Password
		case "REDIS_USER":
			if auth != nil || external != nil {
				continue
			}
		}
		env = append(env, v)
	}
	if auth != nil {
		if len(validation.IsDNS1123Subdomain(auth.SecretName)) != 0 {
			return errors.New("invalid Redis Secret name")
		}
		p.RedisAuth = nil
		for _, item := range []struct{ name, key string }{{"REDIS_PASSWORD", cmp.Or(auth.PasswordKey, "password")}, {"REDIS_USER", auth.UsernameKey}} {
			if item.key == "" {
				continue
			}
			if len(validation.IsConfigMapKey(item.key)) != 0 {
				return errors.New("invalid Redis credential key")
			}
			ref := corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: auth.SecretName}, Key: item.key}
			p.RedisAuth = append(p.RedisAuth, ref)
			env = append(env, corev1.EnvVar{Name: item.name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &ref}})
		}
	}
	container.Env = env
	return nil
}
