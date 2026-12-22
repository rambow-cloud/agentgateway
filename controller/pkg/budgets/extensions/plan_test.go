package extensions

import (
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	network "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

type fields = map[string]any

func TestClassTemplates(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires helm")
	}
	args := []string{"template", "agw", "../../../install/helm/agentgateway", "-n", "system", "--show-only", "templates/budget-extensions.yaml", "--api-versions", "ratelimit.solo.io/v1alpha1/RateLimitConfig"}
	for _, kind := range []string{"Budget", "Policy", "Parameters"} {
		args = append(args, "--api-versions", "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway"+kind)
	}
	args = append(args, "--set", "rateLimiter.redis.external.url=old:6379,rateLimiter.redis.auth.enabled=true,rateLimiter.redis.auth.secretName=old,rateLimiter.redis.certs.enabled=true,extCache.auth.enabled=true")
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	var cm corev1.ConfigMap
	require.NoError(t, yaml.Unmarshal(out, &cm))
	files := fstest.MapFS{}
	for name, raw := range cm.Data {
		files[name] = &fstest.MapFile{Data: []byte(raw)}
	}
	templates, err := Load(files, "system")
	require.NoError(t, err)
	cls := &unstructured.Unstructured{Object: fields{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "GatewayClass", "metadata": fields{"name": "internal", "uid": "one"}}}
	params := func(spec fields) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: fields{"metadata": fields{"namespace": "system"}, "spec": fields{"sharedExtensions": spec}}}
	}
	render := func(p *unstructured.Unstructured) Plan {
		plan, err := templates.Render(cls, p)
		require.NoError(t, err)
		return plan
	}
	check := func(id string) {
		cls.SetName(id)
		plan := render(nil)
		require.Len(t, plan.Objects, 5)
		require.Equal(t, "rate-limiter-identity-"+id, plan.Identity)
		require.Equal(t, "ext-cache-password-"+id, plan.Password)
		for _, obj := range plan.Objects {
			require.Equal(t, cls.GetUID(), obj.GetOwnerReferences()[0].UID)
			require.True(t, strings.HasSuffix(obj.GetName(), "-"+id))
			switch o := obj.(type) {
			case *network.NetworkPolicy:
				require.Equal(t, id, o.Spec.PodSelector.MatchLabels[ClassLabel])
				require.Equal(t, id, o.Spec.Ingress[0].From[0].PodSelector.MatchLabels[ClassLabel])
			case *corev1.Service:
				require.Equal(t, id, o.Spec.Selector[ClassLabel])
			case *appsv1.Deployment:
				require.Equal(t, id, o.Spec.Selector.MatchLabels[ClassLabel])
				require.Equal(t, id, o.Spec.Template.Labels[ClassLabel])
				pod := o.Spec.Template.Spec
				vars := variables(o)
				require.Equal(t, plan.Password, vars["REDIS_PASSWORD"].ValueFrom.SecretKeyRef.Name)
				if pod.Containers[0].Name == "rate-limiter" {
					require.Equal(t, "ext-cache-"+id+":6379", vars["REDIS_URL"].Value)
					require.Equal(t, plan.Identity, pod.Volumes[0].Secret.SecretName)
				}
			}
		}
	}
	encoded := Suffix("regional.west")
	require.NotEqual(t, encoded, Suffix(encoded))
	require.NotEqual(t, encoded, Suffix("regional-west-4c179ef941afdf51"))
	check("internal")
	check("external")
	require.Empty(t, validation.IsDNS1035Label("rate-limiter-"+Suffix("region."+strings.Repeat("a", 62))))
	require.Len(t, render(params(fields{})).Objects, 2)
	require.True(t, render(nil).CountersConfigured)
	require.False(t, render(params(fields{})).CountersConfigured)
	require.False(t, render(params(fields{"ratelimiter": fields{"enabled": true}, "extCache": fields{"enabled": false}})).CountersConfigured)
	require.True(t, render(params(fields{"extCache": fields{"redis": fields{"url": "external:6379"}}})).CountersConfigured)
	require.Empty(t, render(params(fields{"ratelimiter": fields{"enabled": false}})).Objects)
	require.Len(t, render(params(fields{"ratelimiter": fields{"enabled": false}, "extauth": fields{"enabled": true}})).Objects, 3)
	require.Len(t, render(params(fields{"ratelimiter": fields{"enabled": true}})).Objects, 5)
	external := params(fields{"extCache": fields{"redis": fields{"url": "db.example:6380", "db": "3"}, "auth": fields{"secretName": "login", "usernameKey": "name"}}})
	plan := render(external)
	require.Len(t, plan.Objects, 2)
	require.Empty(t, plan.Password)
	vars := variables(plan.Objects[1].(*appsv1.Deployment))
	require.Equal(t, "db.example:6380", vars["REDIS_URL"].Value)
	require.Equal(t, "3", vars["REDIS_DB"].Value)
	require.Equal(t, "login", vars["REDIS_PASSWORD"].ValueFrom.SecretKeyRef.Name)
	require.Equal(t, "name", vars["REDIS_USER"].ValueFrom.SecretKeyRef.Key)
	bad := params(fields{"extCache": fields{"auth": fields{"secretName": "login", "passwordKey": "../bad"}}})
	_, err = templates.Render(cls, bad)
	require.Error(t, err)
	external.SetNamespace("apps")
	_, err = templates.Render(cls, external)
	require.Error(t, err)
	for _, tc := range []struct{ name, old, next string }{
		{"cache.yaml", "      containers:", "      volumes: [{name: identity, emptyDir: {}}]\n      containers:"},
		{"limiter.yaml", "secretName: rate-limiter-identity", "secretName: wrong"},
		{"limiter.yaml", "- name: identity\n        secret:", "- name: identity\n        emptyDir: {}\n      - name: identity\n        secret:"},
	} {
		mutated := strings.Replace(cm.Data[tc.name], tc.old, tc.next, 1)
		require.NotEqual(t, cm.Data[tc.name], mutated)
		files[tc.name].Data = []byte(mutated)
		_, err = Load(files, "system")
		require.ErrorContains(t, err, "invalid Deployment")
		files[tc.name].Data = []byte(cm.Data[tc.name])
	}
	files["limiter.yaml"].Data = nil
	_, err = Load(files, "system")
	require.Error(t, err)
}

func variables(o *appsv1.Deployment) map[string]corev1.EnvVar {
	out := map[string]corev1.EnvVar{}
	for _, v := range o.Spec.Template.Spec.Containers[0].Env {
		out[v.Name] = v
	}
	return out
}
