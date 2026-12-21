package enterprise

import (
	"crypto/rand"
	"io/fs"
	"net/http"
	"strings"
)

// NewUI mounts the same Vite output used by the Standalone gateway.
// An OIDC proxy supplies the caller's bearer token on the server side.
func NewUI(dist fs.FS, api API) (http.Handler, error) {
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return nil, err
	}
	html := strings.Replace(string(index), "<head>", `<head><base href="/ui/" data-kubernetes>`, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		// A proxy may authenticate via a cookie. Never accept a form submission.
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "agentgateway" {
			http.Error(w, "Expected a UI request", http.StatusForbidden)
			return
		}
		api.ServeHTTP(w, r)
	})
	mux.Handle("GET /{$}", http.RedirectHandler("/ui/", http.StatusFound))
	assets := http.StripPrefix("/ui", http.FileServerFS(dist))
	mux.Handle("GET /ui/assets/", assets)
	mux.Handle("GET /ui/favicon.svg", assets)
	mux.HandleFunc("GET /ui/", func(w http.ResponseWriter, r *http.Request) {
		nonce := rand.Text()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'nonce-"+nonce+"'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
		_, _ = w.Write([]byte(strings.Replace(html, "<script>", `<script nonce="`+nonce+`">`, 1)))
	})
	return http.NewCrossOriginProtection().Handler(mux), nil
}
