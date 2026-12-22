package plugins

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/krt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/pluginsdk/krtutil"
)

func TestSecretSnapshot(t *testing.T) {
	stop := t.Context().Done()
	marker := []byte("never-export-secret-data")
	client := kube.NewFakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "system", Name: "rate-limiter-identity"},
		Type:       corev1.SecretTypeTLS, Data: map[string][]byte{"signing-key": marker},
	})
	dbg := new(krt.DebugHandler)
	opts := krtutil.NewKrtOptions(stop, dbg)
	secrets := secretCollection(client, opts)
	public := krt.NewInformer[*corev1.ConfigMap](client, opts.ToOptions("public-config")...)
	client.RunAndWait(stop)
	require.True(t, public.WaitUntilSynced(stop))
	require.True(t, secrets.WaitUntilSynced(stop))
	require.Len(t, secrets.List(), 1)
	snapshot, err := dbg.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(snapshot), "public-config")
	for _, v := range []string{"informer/Secrets", "rate-limiter-identity", "signing-key", base64.StdEncoding.EncodeToString(marker)} {
		require.NotContains(t, string(snapshot), v)
	}
}
