package deployer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/kubetypes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/agentgateway/plugins"
	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
)

func TestEnterpriseParameters(t *testing.T) {
	root := os.Getenv("AGW_CONTRACTS")
	if root == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires reference CRDs and envtest")
	}
	ctx := t.Context()
	dir, err := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	require.NoError(t, err)
	env := envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{filepath.Join(root, "crds"), filepath.Join(strings.TrimSpace(string(dir)), "config/crd/standard")}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	cli, err := apiclient.New(cfg, "test")
	require.NoError(t, err)
	gvr := schema.GroupVersionResource{Group: "enterpriseagentgateway.solo.io", Version: "v1alpha1", Resource: "enterpriseagentgatewayparameters"}
	const kind = "EnterpriseAgentgatewayParameters"
	col := &plugins.AgwCollections{EnterpriseParameters: kclient.NewDelayedInformer[*unstructured.Unstructured](cli, gvr, kubetypes.DynamicInformer, kclient.Filter{})}
	gen := newAgentgatewayParametersHelmValuesGenerator(cli, &Inputs{AgwCollections: col})
	local := &gwv1.LocalParametersReference{Group: gwv1.Group(gvr.Group), Kind: kind, Name: "config"}
	gw := &gwv1.Gateway{Namespace: "apps", Name: "ingress", Spec: gwv1.GatewaySpec{GatewayClassName: "internal", Infrastructure: &gwv1.GatewayInfrastructure{ParametersRef: local}}}
	class := &gwv1.GatewayClass{Name: "internal", Spec: gwv1.GatewayClassSpec{ControllerName: "example.test/gateway", ParametersRef: &gwv1.ParametersReference{
		Group: local.Group, Kind: kind, Namespace: new(gwv1.Namespace("system")), Name: local.Name,
	}}}
	_, err = cli.GatewayAPI().GatewayV1().GatewayClasses().Create(ctx, class, metav1.CreateOptions{})
	require.NoError(t, err)
	type fields = map[string]any
	params := cli.Dynamic().Resource(gvr)
	for _, ns := range []string{"system", "apps"} {
		_, err = cli.Kube().CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		require.NoError(t, err)
		spec := fields{"logging": fields{"level": "debug"}}
		if ns == "system" {
			spec = fields{"sharedExtensions": fields{"ratelimiter": fields{"enabled": true}}, "logging": fields{"level": "info"}}
		}
		_, err = params.Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: fields{"apiVersion": gvr.GroupVersion().String(), "kind": kind, "metadata": fields{"name": local.Name, "namespace": ns}, "spec": spec}}, metav1.CreateOptions{FieldValidation: "Strict"})
		require.NoError(t, err)
	}
	cli.RunAndWait(ctx.Done())
	wait := func(msg string) {
		require.Eventually(t, func() bool {
			r, err := gen.resolveParameters(gw)
			if msg != "" {
				return err != nil && strings.Contains(err.Error(), msg)
			}
			return err == nil && r.gatewayClassAGWP != nil && r.gatewayAGWP != nil && r.gatewayClassAGWP.Spec.Logging.Level == "info" && r.gatewayAGWP.Spec.Logging.Level == "debug"
		}, 10*time.Second, 50*time.Millisecond)
	}
	wait("")
	obj := col.EnterpriseParameters.Get(local.Name, "system")
	require.NotNil(t, obj.Object["spec"].(fields)["sharedExtensions"])
	apps := params.Namespace("apps")
	override, err := apps.Get(ctx, local.Name, metav1.GetOptions{})
	require.NoError(t, err)
	override.Object["spec"].(fields)["sharedExtensions"] = fields{}
	_, err = apps.Update(ctx, override, metav1.UpdateOptions{})
	require.NoError(t, err)
	wait("sharedExtensions requires a GatewayClass")
	require.NoError(t, apps.Delete(ctx, local.Name, metav1.DeleteOptions{}))
	wait("apps/config not found")
}

func TestEnterpriseParametersRedaction(t *testing.T) {
	params := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"env": []any{map[string]any{"name": "PASSWORD", "value": "sensitive"}}, "futureSetting": "private-value"},
	}}
	_, err := proxyParameters(params, true)
	require.ErrorContains(t, err, "unsupported proxy configuration")
	require.NotContains(t, err.Error(), "sensitive")
	require.NotContains(t, err.Error(), "private-value")
}
