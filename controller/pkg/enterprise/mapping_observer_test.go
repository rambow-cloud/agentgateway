package enterprise

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestMappingObservation(t *testing.T) {
	dsn := os.Getenv("AGW_TEST_DIRECTORY_URL")
	if dsn == "" {
		t.Skip("requires disposable directory with mappings.sql")
	}
	ctx := t.Context()
	db, err := OpenDirectory(ctx, dsn)
	check(t, err)
	defer db.Close()
	id := &Identity{cluster: "observation-test", namespaces: []string{"team-a", "team-b"}, controllerNamespace: systemNS}
	a := API{Operator: Operator{Client: contractCluster(t)}, Identity: id, Mappings: db}
	require.Error(t, a.StartMappingObserver(ctx))
	cm := a.Client.Resource(configMaps).Namespace(systemNS)
	_, err = cm.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: `{"attributes":[{"id":"costCenter","expression":"jwt.costCenter"}]}`}}}, metav1.CreateOptions{})
	check(t, err)
	create := func(ns string) string {
		r, err := a.Client.Resource(inventory["traffic.route"]).Namespace(ns).Create(ctx, &object{Object: fields{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "metadata": fields{"name": "chat"}, "spec": fields{}}}, metav1.CreateOptions{})
		check(t, err)
		return string(r.GetUID())
	}
	uid := create("team-a")
	create("team-b")
	check(t, a.observeMappings(ctx))
	checkRows := func(n int) {
		var total int
		check(t, db.QueryRow(ctx, "SELECT count(*) FROM agw_directory_resources WHERE cluster=$1 AND 'costCenter'=ANY(dimensions)", id.cluster).Scan(&total))
		require.Equal(t, n, total)
	}
	checkRows(2)
	mapRoute := func() {
		_, err := db.Exec(ctx, `SELECT agw_directory_map(current_schema(),'a','one',$1,ARRAY[$2::text],'costCenter','u',NULL,
			agw_directory_map(current_schema(),'a','one',$1,ARRAY[$2::text],'costCenter','u',NULL))`, id.cluster, uid)
		check(t, err)
	}
	resolved := func(want bool) {
		var got bool
		check(t, db.QueryRow(ctx, `SELECT agw_directory_resolve(current_schema(),$1,$2,'gateway.networking.k8s.io/v1','HTTPRoute','team-a','chat') IS NOT NULL`, id.cluster, uid).Scan(&got))
		require.Equal(t, want, got)
	}
	mapRoute()
	resolved(true)
	id.namespaces = []string{"team-b"}
	check(t, a.observeMappings(ctx))
	checkRows(1)
	resolved(false)
	id.namespaces = []string{metav1.NamespaceAll}
	check(t, a.observeMappings(ctx))
	resolved(false)
	mapRoute()
	resolved(true)
	check(t, a.Client.Resource(inventory["traffic.route"]).Namespace("team-a").Delete(ctx, "chat", metav1.DeleteOptions{}))
	next := create("team-a")
	check(t, a.observeMappings(ctx))
	resolved(false)
	uid = next
	resolved(false)
	check(t, cm.Delete(ctx, dimensions.Name, metav1.DeleteOptions{}))
	require.Error(t, a.observeMappings(ctx))
	checkRows(2)
}
