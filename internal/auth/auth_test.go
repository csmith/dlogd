package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

const (
	testIssuer = "https://id.example"
	testClient = "client"
	testSecret = "secret"
	testBase   = "https://dlogd.example.ts.net"
)

// provider stands in for Pocket ID without a network. Its token endpoint is a
// RoundTripper, which only answers a request whose verifier matches the PKCE
// challenge from the last authorization URL it was handed (see authorize).
type provider struct {
	t   *testing.T
	key *rsa.PrivateKey

	challenge string
	nonce     string
	down      bool
}

func (p *provider) RoundTrip(r *http.Request) (*http.Response, error) {
	respond := func(code int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: code,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}
	user, pass, _ := r.BasicAuth()
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if r.URL.String() != testIssuer+"/token" || user != testClient || pass != testSecret ||
		r.PostFormValue("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge {
		return respond(http.StatusBadRequest, `{"error":"invalid_grant"}`)
	}
	body, err := json.Marshal(map[string]string{"access_token": "a", "token_type": "Bearer", "id_token": p.idToken()})
	require.NoError(p.t, err)
	return respond(http.StatusOK, string(body))
}

func (p *provider) discover(context.Context) (string, oauth2.Endpoint, oidc.KeySet, error) {
	if p.down {
		return "", oauth2.Endpoint{}, nil, errors.New("down")
	}
	return testIssuer,
		oauth2.Endpoint{
			AuthURL:   testIssuer + "/authorize",
			TokenURL:  testIssuer + "/token",
			AuthStyle: oauth2.AuthStyleInHeader,
		},
		&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&p.key.PublicKey}},
		nil
}

func (p *provider) idToken() string {
	return p.sign(
		p.key,
		"JWT",
		map[string]any{
			"iss":   testIssuer,
			"sub":   "user-1",
			"aud":   testClient,
			"nonce": p.nonce,
			"exp":   time.Now().Add(time.Minute).Unix(),
		},
	)
}

// accessToken is what Pocket ID issues a client-credentials caller for dlogd,
// valid from now for an hour; change applies any overrides.
func (p *provider) accessToken(now time.Time, change func(map[string]any)) string {
	claims := map[string]any{
		"iss": testIssuer,
		"sub": "client-caller",
		"aud": testBase,
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}
	if change != nil {
		change(claims)
	}
	return p.sign(p.key, "at+jwt", claims)
}

func (p *provider) sign(key *rsa.PrivateKey, typ jose.ContentType, claims map[string]any) string {
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType(typ),
	)
	require.NoError(p.t, err)
	payload, err := json.Marshal(claims)
	require.NoError(p.t, err)
	jws, err := signer.Sign(payload)
	require.NoError(p.t, err)
	raw, err := jws.CompactSerialize()
	require.NoError(p.t, err)
	return raw
}

// authorize plays the browser's visit to the provider: it checks the
// authorization URL and returns the state the callback has to carry.
func (p *provider) authorize(location string) string {
	u, err := url.Parse(location)
	require.NoError(p.t, err)
	require.Equal(p.t, testIssuer+"/authorize", u.Scheme+"://"+u.Host+u.Path)
	q := u.Query()
	assert.Equal(p.t, testClient, q.Get("client_id"))
	assert.Equal(p.t, testBase+CallbackPath, q.Get("redirect_uri"))
	assert.Equal(p.t, "S256", q.Get("code_challenge_method"))
	assert.Equal(p.t, "openid", q.Get("scope"))
	p.challenge = q.Get("code_challenge")
	p.nonce = q.Get("nonce")
	return q.Get("state")
}

type harness struct {
	t        *testing.T
	provider *provider
	handler  http.Handler
	now      time.Time
	cookies  map[string]*http.Cookie
	token    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p := &provider{t: t, key: key}

	l, err := New(
		Config{
			Issuer:       testIssuer,
			ClientID:     testClient,
			ClientSecret: testSecret,
			SessionKey:   strings.Repeat("k", 32),
			URL:          testBase + "/",
		},
		"/metrics",
	)
	require.NoError(t, err)

	h := &harness{
		t:        t,
		provider: p,
		now:      time.Date(2026, 11, 8, 14, 0, 0, 0, time.UTC),
		cookies:  map[string]*http.Cookie{},
	}
	l.now = func() time.Time { return h.now }
	l.provider = p.discover
	h.handler = l.Wrap(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("page " + r.URL.RequestURI()))
			},
		),
	)
	return h
}

// do sends a request with the cookies the harness holds, and keeps any the
// response sets, the way a browser would.
func (h *harness) do(method, target string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequestWithContext(
		context.WithValue(h.t.Context(), oauth2.HTTPClient, &http.Client{Transport: h.provider}),
		method,
		target,
		nil,
	)
	for _, c := range h.cookies {
		req.AddCookie(c)
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 || (!c.Expires.IsZero() && !c.Expires.After(h.now)) {
			delete(h.cookies, c.Name)
		} else {
			h.cookies[c.Name] = c
		}
	}
	return rec
}

func (h *harness) logIn(target string) *httptest.ResponseRecorder {
	h.t.Helper()
	rec := h.do(http.MethodGet, target)
	require.Equal(h.t, http.StatusFound, rec.Code)
	return h.do(
		http.MethodGet,
		CallbackPath+"?code=the-code&state="+url.QueryEscape(h.provider.authorize(rec.Header().Get("Location"))),
	)
}

func TestNew_requiresConfig(t *testing.T) {
	valid := Config{ClientID: "c", ClientSecret: "s", SessionKey: strings.Repeat("k", 32), URL: testBase}
	tests := map[string]func(*Config){
		"no client ID":      func(c *Config) { c.ClientID = "" },
		"no client secret":  func(c *Config) { c.ClientSecret = "" },
		"short session key": func(c *Config) { c.SessionKey = strings.Repeat("k", 31) },
		"no URL":            func(c *Config) { c.URL = "" },
		"relative URL":      func(c *Config) { c.URL = "dlogd.example" },
	}
	for name, change := range tests {
		t.Run(
			name,
			func(t *testing.T) {
				cfg := valid
				change(&cfg)
				_, err := New(cfg)
				assert.Error(t, err)
			},
		)
	}
	_, err := New(valid)
	assert.NoError(t, err)
}

func TestLogin_flowReturnsToTheOriginalPage(t *testing.T) {
	h := newHarness(t)

	rec := h.logIn("/c/web-1?tail=50")

	require.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "/c/web-1?tail=50", rec.Header().Get("Location"))
	session := h.cookies[sessionCookie]
	require.NotNil(t, session)
	assert.True(t, session.HttpOnly)
	assert.True(t, session.Secure)
	assert.Equal(t, "/", session.Path)
	assert.Len(t, h.cookies, 1, "the state cookie should be cleared once used")

	rec = h.do(http.MethodGet, "/c/web-1?tail=50")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "page /c/web-1?tail=50", rec.Body.String())
}

func TestLogin_sessionLastsUntilFiveInTheMorning(t *testing.T) {
	h := newHarness(t)
	h.logIn("/")

	// 14:00 UTC on 8 November is 14:00 in London; the session runs to 05:00 on
	// the 9th, regardless of the ID token's one-minute expiry.
	assert.Equal(t, time.Date(2026, 11, 9, 5, 0, 0, 0, time.UTC), h.cookies[sessionCookie].Expires.UTC())

	h.now = time.Date(2026, 11, 9, 4, 59, 0, 0, time.UTC)
	assert.Equal(t, http.StatusOK, h.do(http.MethodGet, "/").Code)

	// Send the cookie past its expiry, to check the server does not take the
	// browser's word for it.
	session := h.cookies[sessionCookie]
	h.now = time.Date(2026, 11, 9, 5, 0, 0, 0, time.UTC)
	h.cookies[sessionCookie] = session
	assert.Equal(t, http.StatusFound, h.do(http.MethodGet, "/").Code)
}

func TestNextReset_acrossClockChanges(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	require.NoError(t, err)

	// The clocks go forward at 01:00 UTC on 29 March 2026 and back at 01:00 UTC
	// on 25 October 2026.
	assert.Equal(
		t,
		time.Date(2026, 3, 29, 4, 0, 0, 0, time.UTC),
		nextReset(time.Date(2026, 3, 28, 22, 0, 0, 0, time.UTC), london).UTC(),
	)
	assert.Equal(
		t,
		time.Date(2026, 10, 25, 5, 0, 0, 0, time.UTC),
		nextReset(time.Date(2026, 10, 24, 22, 0, 0, 0, time.UTC), london).UTC(),
	)
	assert.Equal(
		t,
		time.Date(2026, 11, 10, 5, 0, 0, 0, time.UTC),
		nextReset(time.Date(2026, 11, 9, 5, 0, 0, 0, time.UTC), london).UTC(),
		"a login at exactly 05:00 lasts until the next day's",
	)
}

func TestLogin_exemptPaths(t *testing.T) {
	h := newHarness(t)

	for _, p := range []string{"/static/icon.svg", "/static", "/metrics"} {
		assert.Equal(t, http.StatusOK, h.do(http.MethodGet, p).Code, p)
	}
	for _, p := range []string{"/", "/c/web-1", "/c/web-1/logs", "/metrics/x", "/staticfoo", "/static/../c/web-1"} {
		assert.Equal(t, http.StatusFound, h.do(http.MethodGet, p).Code, p)
	}
	assert.Equal(t, http.StatusFound, h.do(http.MethodGet, "/c/%2E%2E%2Fmetrics").Code)
}

func TestLogin_nonNavigationIsNotRedirected(t *testing.T) {
	h := newHarness(t)
	assert.Equal(t, http.StatusUnauthorized, h.do(http.MethodPost, "/").Code)
}

func TestLogin_apiNeedsAnAccessToken(t *testing.T) {
	h := newHarness(t)

	for _, p := range []string{"/api/containers", "/api/containers/web-1/logs", "/api"} {
		rec := h.do(http.MethodGet, p)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, p)
		assert.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"), p)
	}

	h.token = h.provider.accessToken(h.now, nil)
	for _, p := range []string{"/api/containers", "/api/containers/web-1/logs", "/api"} {
		assert.Equal(t, http.StatusOK, h.do(http.MethodGet, p).Code, p)
	}
	assert.Equal(t, http.StatusFound, h.do(http.MethodGet, "/").Code, "a token is not a login for the pages")
}

func TestLogin_apiDoesNotAcceptASession(t *testing.T) {
	h := newHarness(t)
	h.logIn("/")

	rec := h.do(http.MethodGet, "/api/containers")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
}

func TestLogin_apiRejectsBadTokens(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	tests := map[string]func(h *harness) string{
		"another service's": func(h *harness) string {
			return h.provider.accessToken(h.now, func(c map[string]any) { c["aud"] = "https://other.example" })
		},
		"another issuer's": func(h *harness) string {
			return h.provider.accessToken(h.now, func(c map[string]any) { c["iss"] = "https://evil.example" })
		},
		"expired": func(h *harness) string { return h.provider.accessToken(h.now.Add(-2*time.Hour), nil) },
		"an ID token": func(h *harness) string {
			return h.provider.sign(
				h.provider.key,
				"JWT",
				map[string]any{"iss": testIssuer, "sub": "user-1", "aud": testBase, "exp": h.now.Add(time.Hour).Unix()},
			)
		},
		"signed by another key": func(h *harness) string {
			return h.provider.sign(
				other,
				"at+jwt",
				map[string]any{"iss": testIssuer, "sub": "c", "aud": testBase, "exp": h.now.Add(time.Hour).Unix()},
			)
		},
		"not a JWT": func(*harness) string { return "nonsense" },
	}
	for name, token := range tests {
		t.Run(
			name,
			func(t *testing.T) {
				h := newHarness(t)
				h.token = token(h)
				rec := h.do(http.MethodGet, "/api/containers")
				assert.Equal(t, http.StatusUnauthorized, rec.Code)
				assert.Equal(t, `Bearer error="invalid_token"`, rec.Header().Get("WWW-Authenticate"))
			},
		)
	}
}

func TestLogin_providerDownIsRetried(t *testing.T) {
	h := newHarness(t)
	h.provider.down = true
	assert.Equal(t, http.StatusBadGateway, h.do(http.MethodGet, "/").Code)

	h.token = h.provider.accessToken(h.now, nil)
	assert.Equal(t, http.StatusBadGateway, h.do(http.MethodGet, "/api/containers").Code)

	h.provider.down = false
	assert.Equal(t, http.StatusOK, h.do(http.MethodGet, "/api/containers").Code)
}

func TestLogin_callbackRejects(t *testing.T) {
	t.Run(
		"an unknown state",
		func(t *testing.T) {
			h := newHarness(t)
			assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, CallbackPath+"?code=the-code&state=x").Code)
		},
	)
	t.Run(
		"an expired login",
		func(t *testing.T) {
			h := newHarness(t)
			state := h.provider.authorize(h.do(http.MethodGet, "/").Header().Get("Location"))
			h.now = h.now.Add(loginTimeout)
			assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, CallbackPath+"?code=the-code&state="+state).Code)
		},
	)
	t.Run(
		"a wrong code",
		func(t *testing.T) {
			h := newHarness(t)
			state := h.provider.authorize(h.do(http.MethodGet, "/").Header().Get("Location"))
			assert.Equal(t, http.StatusBadGateway, h.do(http.MethodGet, CallbackPath+"?code=wrong&state="+state).Code)
			assert.NotContains(t, h.cookies, sessionCookie)
		},
	)
	t.Run(
		"a mismatched nonce",
		func(t *testing.T) {
			h := newHarness(t)
			state := h.provider.authorize(h.do(http.MethodGet, "/").Header().Get("Location"))
			h.provider.nonce = "other"
			assert.Equal(t, http.StatusForbidden, h.do(http.MethodGet, CallbackPath+"?code=the-code&state="+state).Code)
			assert.NotContains(t, h.cookies, sessionCookie)
		},
	)
	t.Run(
		"a refusal",
		func(t *testing.T) {
			h := newHarness(t)
			state := h.provider.authorize(h.do(http.MethodGet, "/").Header().Get("Location"))
			assert.Equal(
				t,
				http.StatusForbidden,
				h.do(http.MethodGet, CallbackPath+"?error=access_denied&state="+state).Code,
			)
		},
	)
}

func TestLogin_rejectsForgedSessions(t *testing.T) {
	h := newHarness(t)
	h.logIn("/")
	session := h.cookies[sessionCookie]

	encoded, sig, _ := strings.Cut(session.Value, ".")
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	session.Value = base64.RawURLEncoding.EncodeToString(
		[]byte(strings.Replace(string(payload), "user-1", "user-2", 1)),
	) + "." + sig

	assert.Equal(t, http.StatusFound, h.do(http.MethodGet, "/").Code)
}

func TestLocalPath(t *testing.T) {
	for _, p := range []string{"https://evil.example/", "//evil.example/", `/\evil.example`, ""} {
		assert.Equal(t, "/", localPath(p), p)
	}
	assert.Equal(t, "/c/web-1?tail=5", localPath("/c/web-1?tail=5"))
}
