package enterprise

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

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

func TestMappingConsole(t *testing.T) {
	dsn := os.Getenv("AGW_TEST_DIRECTORY_URL")
	if dsn == "" {
		t.Skip("requires disposable directory with mappings.sql")
	}
	ctx := t.Context()
	db, err := OpenDirectory(ctx, dsn)
	check(t, err)
	defer db.Close()
	_, id := testIdentity(t)
	id.cluster = "console-test"
	id.namespaces = []string{"team-a"}
	api := API{Identity: id, Operator: Operator{Namespace: "team-a"}, CostManagement: true, Mappings: db}
	_, err = db.Exec(ctx, `SELECT agw_directory_observe(current_schema(),'console-test',agw_directory_scan(current_schema(),'console-test'),
		'[{"uid":"x","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"team-a","name":"chat"},
		{"uid":"y","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"team-a","name":"agent"},
		{"uid":"z","kind":"HTTPRoute","api_version":"gateway.networking.k8s.io/v1","namespace":"team-b","name":"chat"}]','{costCenter}')`)
	check(t, err)
	login := func(role string) {
		id.browser.sessions.Add("fixture", browserSession{subject: subject{actor: directoryActor{issuer: "https://idp.example", sub: "u"}, user: "u", roles: []string{role}}, expires: time.Now().Add(time.Minute)})
	}
	change := fields{"actor": "u", "cluster": id.cluster, "organization": "a", "workspace": "one", "uids": []string{"x", "y"}, "dimension": "costCenter", "subject": "u"}
	call := func(body fields, status int) fields {
		t.Helper()
		method := "GET"
		if body != nil {
			method = "POST"
		}
		raw, err := json.Marshal(body)
		check(t, err)
		req := httptest.NewRequest(method, "/api/config/access/mappings", bytes.NewReader(raw))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "fixture"})
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		var data fields
		if status == 200 {
			check(t, json.Unmarshal(w.Body.Bytes(), &data))
			require.NotContains(t, w.Body.String(), "team-b")
		}
		return data
	}
	login("global.Reader")
	require.Equal(t, false, call(nil, 200)["editable"])
	call(change, 403)
	login("global.Admin")
	api.DisableCostWrites = true
	call(change, 403)
	api.DisableCostWrites = false
	page := call(nil, 200)
	require.Len(t, page["resources"], 2)
	require.Len(t, page["workspaces"], 1)
	for key, invalid := range (fields{"actor": "v", "cluster": "other", "uids": []string{"x", "z"}, "organization": "b"}) {
		probe := maps.Clone(change)
		probe[key] = invalid
		status := 403
		if key == "actor" || key == "cluster" {
			status = 412
		}
		call(probe, status)
	}
	preview := call(change, 200)
	require.Len(t, preview["changes"], 2)
	change["confirmed"] = preview
	require.Equal(t, preview, call(change, 200))
	call(change, 409)
	for _, row := range objects(call(nil, 200), "resources") {
		require.Equal(t, true, row["assignment"].(fields)["resolved"])
	}
	var reviewer string
	check(t, db.QueryRow(ctx, "SELECT confirmed_by FROM agw_directory_mappings WHERE cluster=$1 ORDER BY version DESC LIMIT 1", id.cluster).Scan(&reviewer))
	require.Equal(t, "u", reviewer)
	delete(change, "dimension")
	delete(change, "subject")
	delete(change, "confirmed")
	call(change, 400)
	change["release"] = true
	change["confirmed"] = call(change, 200)
	call(change, 200)
	api.Mappings = nil
	call(nil, 404)
}
