package enterprise

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// NewUI mounts the same Vite output used by the Standalone gateway.
// An OIDC proxy supplies the caller's bearer token on the server side.
func NewUI(dist fs.FS, api API) (http.Handler, error) {
	if api.Playground != "" {
		u, err := url.Parse(api.Playground)
		if err != nil || api.Playground != "https://"+u.Host || len(validation.IsDNS1123Subdomain(u.Hostname())) != 0 || strings.HasSuffix(u.Host, ":") {
			return nil, errors.New("playground requires an HTTPS origin without a path")
		}
		if u.Port() != "" {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return nil, errors.New("invalid playground port")
			}
		}
	}
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return nil, err
	}
	html := strings.Replace(string(index), "<head>", `<head><base href="/ui/">`, 1)
	mux := http.NewServeMux()
	mux.Handle("GET /api/auth/login", http.RedirectHandler("/ui/", http.StatusFound))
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
		connect := ""
		if api.Playground != "" {
			connect = " " + api.Playground
		}
		nonce := rand.Text()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'"+connect+"; script-src 'self' 'nonce-"+nonce+"'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
		_, _ = w.Write([]byte(strings.Replace(html, "<script>", `<script nonce="`+nonce+`">`, 1)))
	})
	return http.NewCrossOriginProtection().Handler(mux), nil
}
