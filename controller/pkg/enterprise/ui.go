package enterprise

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// NewUI mounts the same Vite output used by the Standalone gateway.
// Legacy deployments rely on an authenticating ingress.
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
	formAction := "'self'"
	if api.Identity == nil {
		mux.Handle("GET /api/auth/login", http.RedirectHandler("/ui/", http.StatusFound))
	} else {
		api.Identity.registerLogin(mux)
		if api.Identity.connectors != nil {
			mux.HandleFunc("/api/connectors/v1/", api.Identity.connectorAPI)
			mux.HandleFunc("GET /connectors", func(w http.ResponseWriter, r *http.Request) {
				dst := url.URL{Path: "/ui/connectors", RawQuery: r.URL.Query().Encode()}
				http.Redirect(w, r, dst.String(), http.StatusFound)
			})
		}
		// Chromium applies form-action to the logout redirect chain as well.
		if endpoint := api.Identity.browser.logoutURL; endpoint != "" {
			u, _ := url.Parse(endpoint)
			if len(validation.IsDNS1123Subdomain(u.Hostname())) != 0 && net.ParseIP(u.Hostname()) == nil {
				return nil, errors.New("invalid logout origin")
			}
			formAction += " https://" + u.Host
		}
	}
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
	mux.HandleFunc("GET /ui/assets/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// The OpenAPI importer reads public CORS-enabled specs from the browser.
		// Keep the authenticated page and other workers on their own policies.
		if strings.HasPrefix(r.URL.Path, "/ui/assets/openapi.worker-") && strings.HasSuffix(r.URL.Path, ".js") {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self' https:")
		}
		assets.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /ui/favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		assets.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /ui/", func(w http.ResponseWriter, r *http.Request) {
		connect := ""
		if api.Playground != "" && api.Identity == nil {
			connect = " " + api.Playground
		}
		nonce := rand.Text()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'"+connect+"; script-src 'self' 'nonce-"+nonce+"'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; base-uri 'self'; frame-ancestors 'none'; form-action "+formAction)
		_, _ = w.Write([]byte(strings.Replace(html, "<script>", `<script nonce="`+nonce+`">`, 1)))
	})
	return http.NewCrossOriginProtection().Handler(mux), nil
}
