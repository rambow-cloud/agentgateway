package enterprise

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// The browser tests compare generated manifests with this same published example.
func TestComposableAdmission(t *testing.T) {
	client := contractCluster(t)
	data, err := os.ReadFile("../../../ui/tests/composable/petstore.yaml")
	check(t, err)
	resources := []schema.GroupVersionResource{enterpriseBackends, enterpriseBackends, inventory["traffic.route"], inventory["traffic.policy"]}
	docs := strings.Split(string(data), "\n---\n")
	require.Len(t, docs, len(resources))
	for i, doc := range docs {
		o := &object{}
		check(t, yaml.Unmarshal([]byte(doc), o))
		_, err := client.Resource(resources[i]).Namespace(o.GetNamespace()).Create(t.Context(), o, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
		require.NoError(t, err, o.GetName())
	}
}
