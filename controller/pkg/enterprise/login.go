package enterprise

import (
	"crypto/rand"
	"errors"

	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/oauth2"
)

const (
	sessionCookie   = "__Host-agw-session"
	challengeCookie = "__Host-agw-login"
)

type challenge struct {
	state, nonce, verifier, host, returnTo string
	expires                                time.Time
}

type browserSession struct {
	forwardToken string
	subject
	expires time.Time
}

// Only opaque handles leave the single UI replica. Keep the access token only for configured user-scoped services.
type browserLogin struct {
	config       oauth2.Config
	client       *http.Client
	logoutURL    string
	verify       *oidc.IDTokenVerifier
	challenges   *lru.Cache[string, challenge]
	sessions     *lru.Cache[string, browserSession]
	allowedHosts map[string]bool
}

func parseAllowedHosts(raw string) map[string]bool {
	hosts := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		host := strings.ToLower(strings.TrimSpace(part))
		if host != "" {
			hosts[host] = true
		}
	}
	return hosts
}

func newBrowserLogin(provider *oidc.Provider, client *http.Client, uiID string, scopes []string) (*browserLogin, error) {
	var metadata struct {
		Logout string `json:"end_session_endpoint"`
		JWKS   string `json:"jwks_uri"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, err
	}
	endpoint := provider.Endpoint()
	urls := []string{endpoint.AuthURL, endpoint.TokenURL, metadata.JWKS}
	if metadata.Logout != "" {
		urls = append(urls, metadata.Logout)
	}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, errors.New("OIDC discovery requires HTTPS endpoints")
		}
	}
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	pending, _ := lru.New[string, challenge](1024)
	sessions, _ := lru.New[string, browserSession](4096)
	return &browserLogin{
		config:       oauth2.Config{ClientID: uiID, Endpoint: endpoint, Scopes: append([]string{oidc.ScopeOpenID, "profile", "email"}, scopes...)},
		client:       client,
		logoutURL:    metadata.Logout,
		verify:       provider.Verifier(&oidc.Config{ClientID: uiID}),
		challenges:   pending,
		sessions:     sessions,
		allowedHosts: parseAllowedHosts(os.Getenv("OIDC_ALLOWED_HOSTS")),
	}, nil
}

func (b *browserLogin) validHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\?#@") {
		return false
	}
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.Hostname() == "" || u.User != nil || u.Path != "" {
		return false
	}
	if len(b.allowedHosts) > 0 {
		return b.allowedHosts[strings.ToLower(host)]
	}
	return true
}

func setCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Path: "/", MaxAge: age})
}

func (b *browserLogin) session(w http.ResponseWriter, r *http.Request) (browserSession, bool) {
	target := "/ui/login"
	if c, err := r.Cookie(sessionCookie); err == nil {
		if s, ok := b.sessions.Get(c.Value); ok && time.Now().Before(s.expires) {
			return s, true
		}
		b.sessions.Remove(c.Value)
		setCookie(w, sessionCookie, "", -1)
		target += "?status=expired"
	}
	w.Header().Set("Location", target)
	http.Error(w, "Sign in required", http.StatusUnauthorized)
	return browserSession{}, false
}

func (b *browserLogin) configFor(host string) oauth2.Config {
	cfg := b.config
	cfg.RedirectURL = "https://" + host + "/callback"
	return cfg
}

func (b *browserLogin) login(w http.ResponseWriter, r *http.Request) {
	if !b.validHost(r.Host) {
		http.Error(w, "Invalid host", http.StatusBadRequest)
		return
	}
	path := r.URL.Query().Get("returnTo")
	if !strings.HasPrefix(path, "/ui/") || strings.ContainsAny(path, "\\\r\n") {
		path = "/ui/"
	}
	c := challenge{rand.Text(), rand.Text(), oauth2.GenerateVerifier(), r.Host, path, time.Now().Add(5 * time.Minute)}
	key := rand.Text()
	b.challenges.Add(key, c)
	setCookie(w, challengeCookie, key, 300)
	cfg := b.configFor(r.Host)
	http.Redirect(w, r, cfg.AuthCodeURL(c.state, oidc.Nonce(c.nonce), oauth2.S256ChallengeOption(c.verifier)), http.StatusFound)
}

func (id *Identity) callback(w http.ResponseWriter, r *http.Request) {
	b := id.browser
	failure := func() { http.Redirect(w, r, "/ui/login?status=failed", http.StatusSeeOther) }
	cookie, err := r.Cookie(challengeCookie)
	if err != nil {
		failure()
		return
	}
	c, ok := b.challenges.Get(cookie.Value)
	if !ok || c.host != r.Host || c.state != r.URL.Query().Get("state") || !b.challenges.Remove(cookie.Value) {
		failure()
		return
	}
	setCookie(w, challengeCookie, "", -1)
	code := r.URL.Query().Get("code")
	if code == "" || r.URL.Query().Has("error") || !time.Now().Before(c.expires) {
		failure()
		return
	}
	cfg := b.configFor(c.host)
	ctx := oidc.ClientContext(r.Context(), b.client)
	tokens, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(c.verifier))
	if err != nil {
		failure()
		return
	}
	raw, _ := tokens.Extra("id_token").(string)
	identity, err := b.verify.Verify(ctx, raw)
	if err != nil || identity.Nonce != c.nonce {
		failure()
		return
	}
	// Browser roleMapper reads ID token claims. Bearer API requests have
	// only the claims in their independently verified access token.
	user, err := id.subjectFor(identity)
	if err != nil {
		failure()
		return
	}
	access, err := id.accessToken(ctx, tokens.AccessToken)
	if err != nil || access.Subject != identity.Subject {
		failure()
		return
	}
	if old, err := r.Cookie(sessionCookie); err == nil {
		b.sessions.Remove(old.Value)
	}
	if !id.fine && user.coarse(false, false) == nil {
		setCookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, "/ui/login?status=denied", http.StatusSeeOther)
		return
	}
	key := rand.Text()
	expires := access.Expiry
	if identity.Expiry.Before(expires) {
		expires = identity.Expiry
	}
	session := browserSession{subject: user, expires: expires}
	if id.connectors != nil || id.directory != nil {
		session.forwardToken = tokens.AccessToken
	}
	b.sessions.Add(key, session)
	setCookie(w, sessionCookie, key, 0)
	http.Redirect(w, r, c.returnTo, http.StatusSeeOther)
}

func (b *browserLogin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		b.sessions.Remove(c.Value)
	}
	if c, err := r.Cookie(challengeCookie); err == nil {
		b.challenges.Remove(c.Value)
	}
	setCookie(w, sessionCookie, "", -1)
	setCookie(w, challengeCookie, "", -1)
	target := "/logout"
	if b.logoutURL != "" && b.validHost(r.Host) {
		u, _ := url.Parse(b.logoutURL)
		q := u.Query()
		q.Set("client_id", b.config.ClientID)
		q.Set("post_logout_redirect_uri", "https://"+r.Host+target)
		u.RawQuery = q.Encode()
		target = u.String()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (id *Identity) registerLogin(mux *http.ServeMux) {
	for pattern, handler := range map[string]http.HandlerFunc{
		"GET /api/auth/login":   id.browser.login,
		"GET /callback":         id.callback,
		"POST /api/auth/logout": id.browser.logout,
		"GET /logout":           http.RedirectHandler("/ui/login?status=logout", http.StatusSeeOther).ServeHTTP,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			handler(w, r)
		})
	}
}
