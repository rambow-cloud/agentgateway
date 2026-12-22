package enterprise

import (
	"context"
	"os/exec"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/agentgateway/agentgateway/controller/pkg/budgets/extensions"
)

func extensionTemplates(t *testing.T, extra ...string) *extensions.Templates {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires helm")
	}
	args := []string{"template", "agw", "../../install/helm/agentgateway", "-n", systemNS, "--show-only", "templates/budget-extensions.yaml", "--api-versions", "ratelimit.solo.io/v1alpha1/RateLimitConfig"}
	for _, kind := range []string{"Parameters", "Policy", "Budget"} {
		args = append(args, "--api-versions", "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway"+kind)
	}
	args = append(args, extra...)
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	var cm core.ConfigMap
	require.NoError(t, yaml.Unmarshal(out, &cm))
	files := fstest.MapFS{}
	for name, raw := range cm.Data {
		files[name] = &fstest.MapFile{Data: []byte(raw)}
	}
	templates, err := extensions.Load(files, systemNS)
	require.NoError(t, err)
	return templates
}

func TestClassBudgetDelivery(t *testing.T) {
	in := discoveryFixture(t)
	cls := in.classes[0]
	cls.SetUID("1")
	cls.SetGeneration(2)
	index := in.build()
	policy := index.policies[identityOf(in.policies[0])]
	c := &ExtensionController{}
	c.markUnavailable(in, index)
	require.True(t, policy.rlsUnavailable)
	c.applied.Store(&map[types.UID]int64{"1": 2})
	c.markUnavailable(in, index)
	require.False(t, policy.rlsUnavailable)
	cls.SetGeneration(3)
	c.markUnavailable(in, index)
	require.True(t, policy.rlsUnavailable)
	cls.SetGeneration(2)
	cls.SetUID("2")
	c.markUnavailable(in, index)
	require.True(t, policy.rlsUnavailable)
}

func TestExtensionController(t *testing.T) {
	ctx := t.Context()
	client, _ := contractServer(t)
	c := ExtensionController{Operator: Operator{Client: client, Namespace: systemNS}, ControllerName: gatewayController, Templates: extensionTemplates(t)}
	params, err := c.namespaced(enterpriseParameters).Create(ctx, contractSample(t, "parameters"), metav1.CreateOptions{})
	require.NoError(t, err)
	in := discoveryFixture(t)
	class := in.classes[0]
	require.NoError(t, unstructured.SetNestedMap(class.Object, fields{"group": enterpriseParameters.Group, "kind": params.GetKind(), "namespace": systemNS, "name": params.GetName()}, "spec", "parametersRef"))
	class, err = client.Resource(gatewayClasses).Create(ctx, class, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = classParameters(class, nil)
	require.Error(t, err)
	get := func(kind, name string) *object {
		item, err := c.namespaced(extensionResources[kind]).Get(ctx, name+"-agent", metav1.GetOptions{})
		require.NoError(t, err)
		return item
	}
	reconcile := func(p *object) error {
		plan, err := c.Templates.Render(class, p)
		require.NoError(t, err)
		return c.applyClass(ctx, class, plan)
	}
	sync := func() { require.NoError(t, reconcile(params)) }
	sync()
	identity := get("Secret", "rate-limiter-identity")
	var s core.Secret
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(identity.Object, &s))
	require.True(t, extensions.ValidIdentity(s.Data, extensions.Host("agent", systemNS), time.Now()))
	require.False(t, extensions.ValidIdentity(s.Data, extensions.Host("other", systemNS), time.Now()))
	cache := get("Deployment", "ext-cache")
	limiter := get("Deployment", "rate-limiter")
	for _, d := range []*object{limiter, cache} {
		require.True(t, extensionOwned(d, class))
		require.Equal(t, d.GetName(), value(d.Object, "spec", "template", "metadata", "labels", "app"))
	}
	require.Equal(t, "rate-limiter-agent", value(get("Service", "rate-limiter").Object, "spec", "selector", "app"))
	require.Equal(t, "ext-cache-agent", value(get("NetworkPolicy", "ext-cache").Object, "spec", "podSelector", "matchLabels", "app"))
	sync()
	require.Equal(t, cache.GetGeneration(), get("Deployment", "ext-cache").GetGeneration())
	require.Equal(t, identity.GetResourceVersion(), get("Secret", "rate-limiter-identity").GetResourceVersion())
	require.NoError(t, unstructured.SetNestedField(identity.Object, "eA==", "data", "tls.crt"))
	_, err = c.namespaced(secrets).Update(ctx, identity, metav1.UpdateOptions{})
	require.NoError(t, err)
	sync()
	require.Greater(t, get("Deployment", "rate-limiter").GetGeneration(), limiter.GetGeneration())
	require.Equal(t, cache.GetGeneration(), get("Deployment", "ext-cache").GetGeneration())
	defaults := c.Templates
	c.Templates = extensionTemplates(t, "--set", "extCache.service.port=6380,rateLimiter.ports.grpc=8099")
	before := get("Service", "ext-cache")
	sync()
	after := get("Service", "ext-cache")
	require.Equal(t, before.GetUID(), after.GetUID())
	require.Equal(t, value(before.Object, "spec", "clusterIP"), value(after.Object, "spec", "clusterIP"))
	ports := objects(after.Object["spec"].(fields), "ports")
	require.Len(t, ports, 1)
	require.Equal(t, int64(6380), ports[0]["port"])
	ports = objects(get("Service", "rate-limiter").Object["spec"].(fields), "ports")
	require.Len(t, ports, 2)
	require.Equal(t, int64(8099), ports[0]["port"])
	c.Templates = defaults
	sync()
	external := params.DeepCopy()
	require.NoError(t, unstructured.SetNestedMap(external.Object, fields{"redis": fields{"url": "redis.example:6379"}, "auth": fields{"secretName": "login", "usernameKey": "username"}}, "spec", "sharedExtensions", "extCache"))
	require.ErrorContains(t, reconcile(external), "Redis credential unavailable")
	require.Equal(t, cache.GetUID(), get("Deployment", "ext-cache").GetUID())
	login := &object{Object: fields{"apiVersion": "v1", "kind": "Secret", "metadata": fields{"name": "login", "namespace": systemNS}, "data": fields{"password": "eA==", "username": "dXNlcg=="}}}
	login, err = c.namespaced(secrets).Create(ctx, login, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, reconcile(external))
	_, err = c.namespaced(extensionResources["Deployment"]).Get(ctx, cache.GetName(), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	limiter = get("Deployment", "rate-limiter")
	require.NoError(t, unstructured.SetNestedField(login.Object, "eQ==", "data", "password"))
	login, err = c.namespaced(secrets).Update(ctx, login, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, reconcile(external))
	require.Greater(t, get("Deployment", "rate-limiter").GetGeneration(), limiter.GetGeneration())
	anonymous := external.DeepCopy()
	require.NoError(t, unstructured.SetNestedMap(anonymous.Object, fields{"redis": fields{"url": "other.example:6379"}}, "spec", "sharedExtensions", "extCache"))
	noCredentials := func() {
		t.Helper()
		require.NoError(t, reconcile(anonymous))
		containers, _, err := unstructured.NestedSlice(get("Deployment", "rate-limiter").Object, "spec", "template", "spec", "containers")
		require.NoError(t, err)
		for _, v := range objects(containers[0].(fields), "env") {
			require.NotContains(t, []string{"REDIS_PASSWORD", "REDIS_USER"}, value(v, "name"))
		}
	}
	noCredentials()
	sync()
	noCredentials()
	sync()
	current, err := c.namespaced(secrets).Get(ctx, "login", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, login.GetResourceVersion(), current.GetResourceVersion())
	password := get("Secret", "ext-cache-password")
	password.SetOwnerReferences(nil)
	password, err = c.namespaced(secrets).Update(ctx, password, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, reconcile(params), "cannot reconcile Secret")
	// Only watched Gateways activate the class. Explicit disable removes
	// owned resources and leaves a same-name foreign credential alone.
	for _, k := range []string{"ratelimiter", "extCache"} {
		require.NoError(t, unstructured.SetNestedField(params.Object, false, "spec", "sharedExtensions", k, "enabled"))
	}
	_, err = c.namespaced(enterpriseParameters).Update(ctx, params, metav1.UpdateOptions{})
	require.NoError(t, err)
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Start(watch) }()
	_, err = c.namespaced(inventory["traffic.gateway"]).Create(ctx, in.gateways[0], metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := c.namespaced(secrets).Get(ctx, identity.GetName(), metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}, 10*time.Second, 100*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	require.Equal(t, password.GetResourceVersion(), get("Secret", "ext-cache-password").GetResourceVersion())
	for _, kind := range []string{"Service", "Deployment", "NetworkPolicy"} {
		list, err := c.namespaced(extensionResources[kind]).List(ctx, metav1.ListOptions{LabelSelector: extensions.ManagedLabel + "=true"})
		require.NoError(t, err)
		require.Empty(t, list.Items)
	}
}
