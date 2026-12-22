package enterprise

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

// envtest runs the API server and etcd without garbage collection. Start
// only the upstream garbage collector against that disposable API server.
func TestBudgetGarbageCollection(t *testing.T) {
	binary := os.Getenv("AGW_TEST_KUBE_CONTROLLER_MANAGER")
	if binary == "" {
		t.Skip("set AGW_TEST_KUBE_CONTROLLER_MANAGER to a matching kube-controller-manager binary")
	}
	client, cfg := contractServer(t)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	check(t, clientcmd.WriteToFile(api.Config{
		Clusters:  map[string]*api.Cluster{"test": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos: map[string]*api.AuthInfo{"test": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}},
		Contexts:  map[string]*api.Context{"test": {Cluster: "test", AuthInfo: "test"}}, CurrentContext: "test",
	}, path))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--kubeconfig="+path, "--leader-elect=false", "--controllers=garbage-collector-controller", "--secure-port=0", "--bind-address=127.0.0.1")
	cmd.Stderr = os.Stderr
	check(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	op := Operator{Client: client, Namespace: systemNS}
	budgets := op.namespaced(enterpriseBudgets)
	configs := op.namespaced(rateLimitConfigs)
	owner, err := budgets.Create(ctx, contractSample(t, "budget"), metav1.CreateOptions{})
	check(t, err)
	ctrl := BudgetStatusController{Operator: op, limits: cache.NewStore(cache.MetaNamespaceKeyFunc)}
	managed, err := ctrl.applyRateLimit(ctx, owner, rateLimitSpec(owner, map[string]string{"virtualKey": "apiKey.id"}))
	check(t, err)
	independent := &object{Object: fields{"apiVersion": managed.GetAPIVersion(), "kind": managed.GetKind(), "metadata": fields{"name": "independent"}, "spec": managed.Object["spec"]}}
	independent, err = configs.Create(ctx, independent, metav1.CreateOptions{})
	check(t, err)
	check(t, budgets.Delete(ctx, owner.GetName(), metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, err := configs.Get(ctx, managed.GetName(), metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}, 45*time.Second, 200*time.Millisecond)
	kept, err := configs.Get(ctx, independent.GetName(), metav1.GetOptions{})
	check(t, err)
	require.Equal(t, independent.GetUID(), kept.GetUID())
}
