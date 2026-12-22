package deployer

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/kclient"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/apiclient"
	"github.com/agentgateway/agentgateway/controller/pkg/apiclient/fake"
	"github.com/agentgateway/agentgateway/controller/pkg/common"
)

func TestProxyDatabase(t *testing.T) {
	t.Run("fake", func(t *testing.T) { testProxyDatabase(t, fake.NewClient(t)) })
	t.Run("apiserver", func(t *testing.T) {
		if os.Getenv("KUBEBUILDER_ASSETS") == "" {
			t.Skip("requires envtest binaries")
		}
		env := envtest.Environment{UseExistingCluster: new(false)}
		cfg, err := env.Start()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, env.Stop()) })
		cli, err := apiclient.New(cfg, "test")
		require.NoError(t, err)
		testProxyDatabase(t, cli)
	})
}

func testProxyDatabase(t *testing.T, cli apiclient.Client) {
	ctx := t.Context()
	gw := &gwv1.Gateway{Namespace: "apps", Name: "demo", UID: "gateway-id"}
	const name = "demo-agw-database"
	cp := ControlPlaneInfo{ControlPlaneNs: "system", Database: DatabaseSettings{
		Backend: "postgres", SecretName: "shared", SecretKey: "connection", MaxConnections: new(uint32(7)),
	}}
	kube := cli.Kube().CoreV1()
	for _, ns := range []string{"system", "apps"} {
		_, err := kube.Namespaces().Create(ctx, &corev1.Namespace{Name: ns}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	copies := kclient.NewFiltered[*corev1.Secret](cli, kclient.Filter{Namespace: gw.Namespace})
	d := watchDatabase(cli, &Inputs{ControlPlane: cp}, copies)
	cli.RunAndWait(ctx.Done())
	dests := kube.Secrets("apps")
	srcs := kube.Secrets("system")
	render := func() string {
		t.Helper()
		pod := corev1.PodSpec{Containers: []corev1.Container{{Name: "sidecar"}, {Name: "agentgateway", Env: []corev1.EnvVar{
			{Name: "KEEP", Value: "yes"}, {Name: "DATABASE_URL", Value: "override"}, {Name: "BUDGET_BACKEND", Value: "rls"}, {Name: "DATABASE_MAX_CONNECTIONS", Value: "1"},
		}}}}
		dep, ds := &appsv1.Deployment{}, &appsv1.DaemonSet{}
		dep.Spec.Template.Spec = pod
		ds.Spec.Template.Spec = *pod.DeepCopy()
		objs := []common.KubeObject{dep, ds}
		require.NoError(t, d.apply(ctx, gw, objs))
		for _, tpl := range []*corev1.PodTemplateSpec{&dep.Spec.Template, &ds.Spec.Template} {
			require.Empty(t, tpl.Spec.Containers[0].Env)
			got := tpl.Spec.Containers[1].Env
			require.Len(t, got, 4)
			require.Equal(t, "KEEP", got[0].Name)
			require.Equal(t, "postgres", got[1].Value)
			require.Equal(t, "DATABASE_URL", got[2].Name)
			ref := got[2].ValueFrom.SecretKeyRef
			require.Equal(t, name, ref.Name)
			require.Equal(t, "url", ref.Key)
			require.Nil(t, ref.Optional)
			require.Equal(t, "7", got[3].Value)
			require.NotEmpty(t, tpl.Annotations["checksum/database"])
		}
		b, err := json.Marshal(objs)
		require.NoError(t, err)
		require.NotContains(t, string(b), "private")
		return dep.Spec.Template.Annotations["checksum/database"]
	}
	missing := render()
	_, err := dests.Get(ctx, name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	src := &corev1.Secret{Name: "shared", Namespace: "system", Data: map[string][]byte{"connection": []byte("postgres://private@db/a"), "token": []byte("private")}}
	src, err = srcs.Create(ctx, src, metav1.CreateOptions{})
	require.NoError(t, err)
	wait := func() {
		require.Eventually(t, func() bool {
			s := d.source.Get("shared", "system")
			return s != nil && string(s.Data["connection"]) == string(src.Data["connection"])
		}, 3*time.Second, 10*time.Millisecond)
	}
	wait()
	first := render()
	require.NotEqual(t, missing, first)
	require.Equal(t, first, render())
	check := func() *corev1.Secret {
		s, err := dests.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, ownedDatabase(s, gw))
		require.Equal(t, map[string][]byte{"url": src.Data["connection"]}, s.Data)
		return s
	}
	before := check()
	src.Data["connection"] = []byte("postgres://private@db/b")
	src, err = srcs.Update(ctx, src, metav1.UpdateOptions{})
	require.NoError(t, err)
	wait()
	second := render()
	after := check()
	if before.ResourceVersion != "" {
		require.NotEqual(t, before.ResourceVersion, after.ResourceVersion)
		require.NotEqual(t, first, second)
	}
	require.Eventually(t, func() bool {
		return ownedDatabase(copies.Get(name, gw.Namespace), gw)
	}, 3*time.Second, 10*time.Millisecond)
	disabled := watchDatabase(cli, &Inputs{ControlPlane: ControlPlaneInfo{Database: DatabaseSettings{Backend: "rls"}}}, copies)
	revert := &appsv1.Deployment{}
	proxy := corev1.Container{Name: "agentgateway", Env: []corev1.EnvVar{
		{Name: "BUDGET_BACKEND", Value: "postgres"}, {Name: "DATABASE_URL", Value: "unrelated"},
	}}
	revert.Spec.Template.Spec.Containers = []corev1.Container{proxy}
	require.NoError(t, disabled.apply(ctx, gw, []common.KubeObject{revert}))
	require.Equal(t, []corev1.EnvVar{
		{Name: "DATABASE_URL", Value: "unrelated"}, {Name: "BUDGET_BACKEND", Value: "rls"},
	}, revert.Spec.Template.Spec.Containers[0].Env)
	require.Empty(t, revert.Spec.Template.Annotations)
	_, err = dests.Get(ctx, name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	render()
	recreated := gw.DeepCopy()
	recreated.UID = "new-gateway"
	_, err = d.sync(ctx, recreated, name)
	require.ErrorIs(t, err, ErrResourceUnavailable)
	require.NoError(t, srcs.Delete(ctx, "shared", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return d.source.Get("shared", "system") == nil }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, missing, render())
	_, err = dests.Get(ctx, name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = dests.Create(ctx, &corev1.Secret{Name: name, Namespace: "apps", Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"url": []byte("private")}}, metav1.CreateOptions{})
	require.NoError(t, err)
	src.ResourceVersion, src.UID = "", ""
	_, err = srcs.Create(ctx, src, metav1.CreateOptions{})
	require.NoError(t, err)
	wait()
	_, err = d.sync(ctx, gw, name)
	require.ErrorIs(t, err, ErrResourceUnavailable)
	require.NotContains(t, err.Error(), "private")
	untouched, err := dests.Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "private", string(untouched.Data["url"]))
}
