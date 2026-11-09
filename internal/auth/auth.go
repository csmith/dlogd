package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the session reset is in Europe/London, and the image ships without zoneinfo

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	// CallbackPath is where the provider sends the browser back to. Register
	// dlogd's URL with this path appended as the client's callback URL.
	CallbackPath = "/auth/callback"

	sessionCookie     = "auth_session"
	stateCookiePrefix = "auth_state_"
	loginTimeout      = 10 * time.Minute
	minKeyLength      = 32
)

type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	SessionKey   string
	// URL is dlogd's public URL: the base of the callback URL, and the audience
	// API tokens must name.
	URL string
}

// Login puts dlogd behind Pocket ID. Web pages need a login, through an
// OpenID Connect authorization-code flow with PKCE, and the API needs an
// RFC 9068 access token for dlogd's own URL, sent as "Authorization: Bearer
// <token>". Any valid token gives full access to the API; there are no scopes.
type Login struct {
	clientID     string
	clientSecret string
	key          []byte
	base         string
	london       *time.Location
	exempt       []string
	now          func() time.Time
	// provider finds the issuer, its endpoints and its signing keys.
	provider func(context.Context) (issuer string, endpoint oauth2.Endpoint, keys oidc.KeySet, err error)

	mu        sync.Mutex
	discovery *discovery
}

// discovery is everything built from the provider's discovery document.
type discovery struct {
	oauth  *oauth2.Config
	id     *oidc.IDTokenVerifier
	access *oidc.IDTokenVerifier
}

// New checks cfg and returns a Login that requires it on everything except
// /static/, CallbackPath and the exempt paths, which are matched exactly.
func New(cfg Config, exempt ...string) (*Login, error) {
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("the OIDC client ID and secret must both be set")
	}
	if len(cfg.SessionKey) < minKeyLength {
		return nil, fmt.Errorf("the OIDC session key must be at least %d characters", minKeyLength)
	}
	if cfg.URL == "" {
		return nil, errors.New("the URL must be set")
	}
	base := strings.TrimSuffix(cfg.URL, "/")
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("the URL %q must be an absolute http or https URL", cfg.URL)
	}
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		return nil, fmt.Errorf("load session reset time zone: %w", err)
	}
	return &Login{
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		key:          []byte(cfg.SessionKey),
		base:         base,
		london:       london,
		exempt:       exempt,
		now:          time.Now,
		provider: func(ctx context.Context) (string, oauth2.Endpoint, oidc.KeySet, error) {
			return discoverProvider(ctx, cfg.Issuer)
		},
	}, nil
}

func discoverProvider(ctx context.Context, issuer string) (string, oauth2.Endpoint, oidc.KeySet, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return "", oauth2.Endpoint{}, nil, err
	}
	var claims struct {
		JWKS string `json:"jwks_uri"`
	}
	if err := provider.Claims(&claims); err != nil {
		return "", oauth2.Endpoint{}, nil, err
	}
	return issuer, provider.Endpoint(), oidc.NewRemoteKeySet(ctx, claims.JWKS), nil
}

// Wrap requires a session or token on next, and serves the login callback.
func (l *Login) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch {
			case l.isExempt(r.URL):
				next.ServeHTTP(w, r)
			case r.URL.Path == CallbackPath && r.URL.EscapedPath() == CallbackPath:
				if r.Method != http.MethodGet {
					http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
					return
				}
				l.handleCallback(w, r)
			case isAPI(r.URL):
				l.requireToken(next, w, r)
			case l.hasSession(r):
				next.ServeHTTP(w, r)
			case r.Method != http.MethodGet && r.Method != http.MethodHead:
				// Only a navigation can usefully be sent off to log in.
				http.Error(w, "Not logged in", http.StatusUnauthorized)
			default:
				l.redirectToProvider(w, r)
			}
		},
	)
}

// isExempt and isAPI require both paths canonical, since the mux routes on the
// escaped one: "/c/%2E%2E%2Fmetrics" must not pass as "/metrics".
func (l *Login) isExempt(u *url.URL) bool {
	return l.exemptPath(u.Path) && l.exemptPath(u.EscapedPath())
}

func (l *Login) exemptPath(p string) bool {
	return canonical(p) && (under(p, "/static") || slices.Contains(l.exempt, p))
}

func isAPI(u *url.URL) bool {
	return canonical(u.Path) && canonical(u.EscapedPath()) && under(u.Path, "/api") && under(u.EscapedPath(), "/api")
}

func canonical(p string) bool {
	clean := path.Clean(p)
	return p == clean || p == clean+"/"
}

func under(p, prefix string) bool {
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

// requireToken lets an API request through only with a valid access token for
// dlogd. The provider being unreachable is not the caller's fault, so it is a
// 502 rather than a 401 the caller might act on by fetching a new token.
func (l *Login) requireToken(next http.Handler, w http.ResponseWriter, r *http.Request) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "An access token is required", http.StatusUnauthorized)
		return
	}
	d, err := l.discover(r.Context())
	if err != nil {
		slog.Error("Failed to set up token verification", "error", err)
		http.Error(w, "Token verification is unavailable", http.StatusBadGateway)
		return
	}
	if err := verifyAccessToken(r.Context(), d.access, raw); err != nil {
		slog.Warn("Rejected API access token", "error", err, "path", r.URL.Path)
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "Invalid access token", http.StatusUnauthorized)
		return
	}
	next.ServeHTTP(w, r)
}

// verifyAccessToken checks the signature, issuer, expiry and audience through
// v, then the RFC 9068 type, which is what stops an ID token standing in for
// an access token.
func verifyAccessToken(ctx context.Context, v *oidc.IDTokenVerifier, raw string) error {
	if _, err := v.Verify(ctx, raw); err != nil {
		return err
	}
	encoded, _, _ := strings.Cut(raw, ".")
	header, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return fmt.Errorf("decode token header: %w", err)
	}
	var h struct {
		Type string `json:"typ"`
	}
	if err := json.Unmarshal(header, &h); err != nil {
		return fmt.Errorf("parse token header: %w", err)
	}
	if t := strings.ToLower(h.Type); t != "at+jwt" && t != "application/at+jwt" {
		return fmt.Errorf("token type %q is not an access token", h.Type)
	}
	return nil
}

// session is kept in a signed cookie rather than a store, so it survives
// restarts as long as the signing key stays the same. It lasts until the next
// 05:00 Europe/London after login, whatever the ID token's own expiry.
type session struct {
	Subject string    `json:"sub"`
	Expires time.Time `json:"exp"`
}

func (l *Login) hasSession(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	var s session
	return l.open(sessionCookie, cookie.Value, &s) && l.now().Before(s.Expires)
}

// pending is what the callback needs to finish a login. It is kept in a cookie
// named after the state, so several tabs sent to log in at once each find
// their own.
type pending struct {
	Verifier string    `json:"verifier"`
	Nonce    string    `json:"nonce"`
	Return   string    `json:"return"`
	Expires  time.Time `json:"exp"`
}

func (l *Login) redirectToProvider(w http.ResponseWriter, r *http.Request) {
	d, err := l.discover(r.Context())
	if err != nil {
		slog.Error("Failed to set up login", "error", err)
		http.Error(w, "Login is unavailable", http.StatusBadGateway)
		return
	}

	state := rand.Text()
	p := pending{
		Verifier: oauth2.GenerateVerifier(),
		Nonce:    rand.Text(),
		Return:   r.URL.RequestURI(),
		Expires:  l.now().Add(loginTimeout),
	}
	name := stateCookiePrefix + state
	value, err := l.seal(name, p)
	if err != nil {
		slog.Error("Failed to start login", "error", err)
		http.Error(w, "Login is unavailable", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, l.cookie(name, value, CallbackPath, p.Expires))
	http.Redirect(
		w,
		r,
		d.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(p.Verifier), oidc.Nonce(p.Nonce)),
		http.StatusFound,
	)
}

func (l *Login) handleCallback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	name := stateCookiePrefix + query.Get("state")
	cookie, err := r.Cookie(name)
	var p pending
	if query.Get("state") == "" || err != nil || !l.open(name, cookie.Value, &p) || !l.now().Before(p.Expires) {
		http.Error(w, "This login has expired; go back to the page and try again", http.StatusBadRequest)
		return
	}

	d, err := l.discover(r.Context())
	if err != nil {
		slog.Error("Failed to set up login", "error", err)
		http.Error(w, "Login is unavailable", http.StatusBadGateway)
		return
	}
	http.SetCookie(w, l.cookie(name, "", CallbackPath, time.Unix(0, 0)))

	if e := query.Get("error"); e != "" {
		slog.Warn("Login refused by provider", "error", e, "description", query.Get("error_description"))
		http.Error(w, "Login was refused", http.StatusForbidden)
		return
	}

	token, err := d.oauth.Exchange(r.Context(), query.Get("code"), oauth2.VerifierOption(p.Verifier))
	if err != nil {
		slog.Error("Failed to exchange login code", "error", err)
		http.Error(w, "Login failed", http.StatusBadGateway)
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		slog.Error("Login token response had no ID token")
		http.Error(w, "Login failed", http.StatusBadGateway)
		return
	}
	id, err := d.id.Verify(r.Context(), raw)
	if err != nil || id.Nonce != p.Nonce {
		slog.Warn("Rejected login ID token", "error", err)
		http.Error(w, "Login failed", http.StatusForbidden)
		return
	}

	s := session{Subject: id.Subject, Expires: nextReset(l.now(), l.london)}
	value, err := l.seal(sessionCookie, s)
	if err != nil {
		slog.Error("Failed to create session", "error", err)
		http.Error(w, "Login failed", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, l.cookie(sessionCookie, value, "/", s.Expires))
	http.Redirect(w, r, localPath(p.Return), http.StatusFound)
}

// discover finds the provider on first use rather than at startup, so dlogd
// starts while it is down, and keeps the result. A failure is not kept, so the
// next request tries again. The signing keys are fetched on the first
// verification, and again when a token is signed with a key not yet seen.
func (l *Login) discover(ctx context.Context) (*discovery, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.discovery != nil {
		return l.discovery, nil
	}

	// The provider keeps the context for fetching keys later, so it must not be
	// the request's, which ends with the request.
	issuer, endpoint, keys, err := l.provider(context.WithoutCancel(ctx))
	if err != nil {
		return nil, fmt.Errorf("discover OIDC provider: %w", err)
	}
	l.discovery = &discovery{
		oauth: &oauth2.Config{
			ClientID:     l.clientID,
			ClientSecret: l.clientSecret,
			Endpoint:     endpoint,
			RedirectURL:  l.base + CallbackPath,
			Scopes:       []string{oidc.ScopeOpenID},
		},
		id:     oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: l.clientID, Now: l.now}),
		access: oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: l.base, Now: l.now}),
	}
	return l.discovery, nil
}

// cookie is marked Secure only when dlogd is served over HTTPS, which leaves
// local runs on http://localhost working.
func (l *Login) cookie(name, value, path string, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		Expires:  expires,
		HttpOnly: true,
		Secure:   strings.HasPrefix(l.base, "https://"),
		// Lax rather than Strict: the provider's redirect back to the callback is a
		// cross-site navigation, and it has to carry the state cookie.
		SameSite: http.SameSiteLaxMode,
	}
}

// seal signs v under the cookie's name as well as the key, so a valid value
// for one cookie is not accepted for another.
func (l *Login) seal(name string, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + base64.RawURLEncoding.EncodeToString(l.mac(name, encoded)), nil
}

func (l *Login) open(name, value string, v any) bool {
	encoded, sig, ok := strings.Cut(value, ".")
	if !ok {
		return false
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(mac, l.mac(name, encoded)) {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	return json.Unmarshal(payload, v) == nil
}

func (l *Login) mac(name, encoded string) []byte {
	h := hmac.New(sha256.New, l.key)
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write([]byte(encoded))
	return h.Sum(nil)
}

// nextReset is the first 05:00 in loc strictly after t. Both instants are
// built with time.Date, so it is still 05:00 on the days the clocks change.
func nextReset(t time.Time, loc *time.Location) time.Time {
	local := t.In(loc)
	reset := time.Date(local.Year(), local.Month(), local.Day(), 5, 0, 0, 0, loc)
	if !reset.After(local) {
		reset = time.Date(local.Year(), local.Month(), local.Day()+1, 5, 0, 0, 0, loc)
	}
	return reset
}

// localPath keeps the post-login redirect on dlogd. The stored value is
// signed, so this is a second check rather than the only one.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, `/\`) {
		return "/"
	}
	return p
}
