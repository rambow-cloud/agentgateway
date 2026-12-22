package enterprise

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScopedDirectory(t *testing.T) {
	issuer, id := testIdentity(t)
	api := API{Identity: id, Operator: Operator{Namespace: "red"}}
	get := func(filter string, token string, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/config/access/directory?"+filter, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		} else {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "fixture"})
		}
		r.Header.Set("X-Forwarded-User", "u")
		api.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, w.Body.String())
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		return w.Body.String()
	}
	token := issuer.sign(fields{"sub": "u", "preferred_username": "u"})
	get("kind=members", token, 404)
	dsn := os.Getenv("AGW_TEST_DIRECTORY_URL")
	// TCP succeeds but the peer never answers the PostgreSQL startup packet.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	db, err := OpenDirectory(t.Context(), "postgres://"+listener.Addr().String()+"/unused?sslmode=disable")
	require.NoError(t, err)
	api.Directory = db
	start := time.Now()
	get("kind=members", token, 503)
	require.Less(t, time.Since(start), 6*time.Second)
	db.Close()
	for _, query := range []string{"kind=members&limit=0", "kind=members&offset=-1", "kind=members&actor=u", "kind=members&kind=organizations", "kind=unknown"} {
		get(query, token, 400)
	}
	if dsn == "" {
		return
	}
	db, err = OpenDirectory(t.Context(), dsn)
	require.NoError(t, err)
	defer db.Close()
	api.Directory = db
	// Matching sub and username at a different verified issuer do not identify u.
	get("kind=members", token, 403)
	login := func(sub string) {
		id.browser.sessions.Add("fixture", browserSession{subject: subject{actor: directoryActor{issuer: "https://idp.example", sub: sub}, user: "u", roles: []string{"global.Reader"}}, expires: time.Now().Add(time.Minute)})
	}
	login("u")
	require.JSONEq(t, `{"items":[{"id":"v","name":"Alice","admin":false,"suspended":true,"organization":"a"}],"total":2}`, get("kind=members&organization=a&limit=1&offset=1", "", 200))
	require.JSONEq(t, `{"items":[{"id":"one","name":"Ops","organization":"a"}],"total":1}`, get("kind=workspaces&q=OPS", "", 200))
	for _, filter := range []string{"kind=members&organization=b&id=v", "kind=workspaces&organization=b", "kind=organizations&organization=hidden", "kind=members&q=%25"} {
		require.JSONEq(t, `{"items":[],"total":0}`, get(filter, "", 200))
	}
	login("v")
	get("kind=members", "", 403)
}
