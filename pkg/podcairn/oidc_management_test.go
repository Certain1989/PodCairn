package podcairn

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
)

const syntheticOIDCSecret = "synthetic-confidential-client-secret"
const syntheticOIDCClient = "synthetic-client"

type oidcTestCode struct{ nonce, challenge, mode string }
type oidcFixture struct {
	callbackOrigin      string
	server              *httptest.Server
	signer, wrongSigner jose.Signer
	key                 jose.JSONWebKey
	mu                  sync.Mutex
	codes               map[string]oidcTestCode
	mode                string
	offline             atomic.Bool
	requests, exchanges atomic.Int64
	postAuth            bool
}

func newOIDCFixture(t *testing.T, postAuth bool) *oidcFixture {
	t.Helper()
	k, e := rsa.GenerateKey(rand.Reader, 2048)
	catMust(t, e)
	wrong, e := rsa.GenerateKey(rand.Reader, 2048)
	catMust(t, e)
	opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "synthetic-signing-key")
	signer, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: k}, opts)
	catMust(t, e)
	bad, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: wrong}, opts)
	catMust(t, e)
	f := &oidcFixture{callbackOrigin: "https://podcairn.invalid", signer: signer, wrongSigner: bad, key: jose.JSONWebKey{Key: &k.PublicKey, KeyID: "synthetic-signing-key", Algorithm: string(jose.RS256), Use: "sig"}, codes: map[string]oidcTestCode{}, postAuth: postAuth}
	s := httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.server = s
	s.StartTLS()
	t.Cleanup(s.Close)
	return f
}
func (f *oidcFixture) issuer() string      { return f.server.URL + "/issuer/" }
func (f *oidcFixture) setMode(mode string) { f.mu.Lock(); f.mode = mode; f.mu.Unlock() }
func (f *oidcFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if f.offline.Load() {
		http.Error(w, "synthetic-provider-offline", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/issuer/.well-known/openid-configuration":
		auth := "client_secret_basic"
		if f.postAuth {
			auth = "client_secret_post"
		}
		metadata := map[string]any{"issuer": f.issuer(), "authorization_endpoint": f.server.URL + "/authorize", "token_endpoint": f.server.URL + "/token", "jwks_uri": f.server.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}, "token_endpoint_auth_methods_supported": []string{auth}, "code_challenge_methods_supported": []string{"S256"}}
		f.mu.Lock()
		mode := f.mode
		f.mu.Unlock()
		switch mode {
		case "discovery-issuer":
			metadata["issuer"] = f.server.URL + "/wrong"
		case "insecure-endpoint":
			metadata["token_endpoint"] = "http://provider.invalid/token"
		case "no-pkce":
			metadata["code_challenge_methods_supported"] = []string{"plain"}
		case "redirect-discovery":
			w.Header().Set("Location", f.server.URL+"/keys")
			w.WriteHeader(302)
			return
		case "oversize":
			_, _ = io.WriteString(w, strings.Repeat("x", oidcResponseLimit+1))
			return
		}
		_ = json.NewEncoder(w).Encode(metadata)
	case "/authorize":
		q := r.URL.Query()
		if r.Method != "GET" || q.Get("response_type") != "code" || q.Get("client_id") != syntheticOIDCClient || q.Get("redirect_uri") != f.callbackOrigin+oidcCallbackPath || !oidcHandle(q.Get("nonce")) || !oidcHandle(q.Get("state")) || !oidcHandle(q.Get("code_challenge")) || q.Get("code_challenge_method") != "S256" || !strings.Contains(q.Get("scope"), "openid") || q.Has("client_secret") {
			http.Error(w, "invalid authorization", 400)
			return
		}
		code, e := oidcRandom()
		if e != nil {
			http.Error(w, "random unavailable", 500)
			return
		}
		f.mu.Lock()
		f.codes[code] = oidcTestCode{q.Get("nonce"), q.Get("code_challenge"), f.mode}
		f.mu.Unlock()
		v := url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {f.issuer()}, "session_state": {"synthetic-provider-session"}}
		w.Header().Set("Location", q.Get("redirect_uri")+"?"+v.Encode())
		w.WriteHeader(303)
	case "/token":
		f.exchanges.Add(1)
		if r.Method != "POST" || r.ParseForm() != nil {
			http.Error(w, "invalid exchange", 400)
			return
		}
		user, secret, ok := r.BasicAuth()
		if f.postAuth {
			user, secret, ok = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret"), true
		}
		f.mu.Lock()
		c, found := f.codes[r.PostForm.Get("code")]
		delete(f.codes, r.PostForm.Get("code"))
		f.mu.Unlock()
		if !ok || user != syntheticOIDCClient || secret != syntheticOIDCSecret || !found || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != f.callbackOrigin+oidcCallbackPath || oauth2.S256ChallengeFromVerifier(r.PostForm.Get("code_verifier")) != c.challenge {
			http.Error(w, "invalid exchange", 400)
			return
		}
		now := time.Now()
		claims := map[string]any{"iss": f.issuer(), "aud": syntheticOIDCClient, "sub": "synthetic-subject", "nonce": c.nonce, "groups": []string{"archive-admins"}, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
		signer := f.signer
		switch c.mode {
		case "wrong-signature":
			signer = f.wrongSigner
		case "wrong-nonce":
			claims["nonce"] = "incorrect"
		case "wrong-issuer":
			claims["iss"] = f.server.URL + "/wrong"
		case "wrong-audience":
			claims["aud"] = "other-client"
		case "wrong-azp":
			claims["azp"] = "other-client"
		case "multi-aud":
			claims["aud"] = []string{syntheticOIDCClient, "other-client"}
		case "expired":
			claims["exp"] = now.Add(-time.Minute).Unix()
		case "future-issued":
			claims["iat"] = now.Add(10 * time.Minute).Unix()
		case "wrong-subject":
			claims["sub"] = "other-subject"
		case "wrong-group":
			claims["groups"] = []string{"archive-admins-other"}
		case "bad-group-type":
			claims["groups"] = "archive-admins"
		case "no-group":
			delete(claims, "groups")
		case "wrong-access-hash":
			claims["at_hash"] = "incorrect"
		case "provider-error":
			http.Error(w, "synthetic-sensitive-error "+syntheticOIDCSecret, 500)
			return
		case "client-refused":
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"synthetic-sensitive-error"}`)
			return
		case "code-refused":
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"synthetic-sensitive-error"}`)
			return
		case "no-id-token":
			_, _ = io.WriteString(w, `{"access_token":"synthetic-access-token","token_type":"Bearer"}`)
			return
		case "unreadable-id-token":
			_, _ = io.WriteString(w, `{"access_token":"synthetic-access-token","token_type":"Bearer","id_token":"synthetic.encrypted.token.of.five"}`)
			return
		case "shared-secret-signature":
			k, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte(syntheticOIDCSecret)}, nil)
			if e != nil {
				http.Error(w, "sign unavailable", 500)
				return
			}
			signer = k
		case "group-case":
			claims["groups"] = []string{"Archive-Admins"}
		case "short-expiry":
			claims["exp"] = now.Add(20 * time.Second).Unix()
		}
		signed, e := jwt.Signed(signer).Claims(claims).Serialize()
		if e != nil {
			http.Error(w, "sign unavailable", 500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-access-token", "refresh_token": "synthetic-refresh-token", "token_type": "Bearer", "id_token": signed, "expires_in": 3600})
	case "/keys":
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{f.key}})
	default:
		http.NotFound(w, r)
	}
}
func oidcConfig(t *testing.T, f *oidcFixture) Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "oidc-secret")
	catMust(t, os.WriteFile(p, []byte(syntheticOIDCSecret+"\n"), 0600))
	return Config{ManagementMode: "oidc", PublicOrigin: "https://podcairn.invalid", TrustedProxyIP: "127.0.0.1", ListenAddr: "127.0.0.1:8080", OIDCIssuer: f.issuer(), OIDCClientID: syntheticOIDCClient, OIDCClientSecretFile: p, OIDCAllowedSubject: "synthetic-subject", OIDCRequiredGroup: "archive-admins", OIDCProviderName: "Synthetic <provider>", PollInterval: time.Hour, LogFormat: "text"}
}
func oidcGate(t *testing.T, cfg Config, f *oidcFixture) *authGate {
	t.Helper()
	g, e := managementGate(cfg)
	catMust(t, e)
	// Only the synthetic server's certificate is trusted by this test transport.
	g.oidc.client.Transport.(*oidcTransport).base = f.server.Client().Transport
	return g
}
func oidcRequest(method, target string, form url.Values, cookies ...*http.Cookie) *http.Request {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := protectedRequest(method, target, body)
	// Model the origin-form request seen by the production HTTP server.
	r.URL.Scheme, r.URL.Host = "", ""
	r.RequestURI = r.URL.RequestURI()
	r.Header.Del("Authorization")
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}
func oidcCookie(t *testing.T, w *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	t.Fatal("expected session cookie absent")
	return nil
}
func oidcStart(t *testing.T, h http.Handler, f *oidcFixture, pending ...*http.Cookie) (*http.Cookie, string) {
	t.Helper()
	w := request(h, oidcRequest("GET", oidcLoginPath, nil, pending...))
	if w.Code != 303 {
		t.Fatalf("login status %d", w.Code)
	}
	c := oidcCookie(t, w, oidcTransactionCookie)
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
		t.Fatal("transaction cookie policy")
	}
	client := *f.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, e := client.Get(w.Header().Get("Location"))
	if e != nil {
		t.Fatal("synthetic authorize transport failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 303 {
		t.Fatalf("authorize status %d", res.StatusCode)
	}
	callback, e := url.Parse(res.Header.Get("Location"))
	catMust(t, e)
	if callback.Scheme != "https" || callback.Host != "podcairn.invalid" || callback.Path != oidcCallbackPath {
		t.Fatal("invalid callback destination")
	}
	return c, callback.RequestURI()
}

func TestOIDCNativeLoginLifecycle(t *testing.T) {
	f := newOIDCFixture(t, false)
	cfg := oidcConfig(t, f)
	g := oidcGate(t, cfg, f)
	app := browserDocumentApp(t)
	app.Tmpl = loadTemplates(true)
	h := g.middleware(app.routes())
	if f.requests.Load() != 0 {
		t.Fatal("startup contacted provider")
	}
	page := request(h, oidcRequest("GET", "/", nil))
	if page.Code != 401 || !strings.Contains(page.Body.String(), "Synthetic &lt;provider&gt;") || page.Header().Get("Referrer-Policy") != "no-referrer" || page.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("login page policy")
	}
	icon, err := staticFiles.ReadFile("static/favicon.svg")
	catMust(t, err)
	if !bytes.Contains(page.Body.Bytes(), icon) || strings.Contains(page.Body.String(), `src="/static/favicon.svg"`) {
		t.Fatal("sign-in branding depends on an authenticated asset request")
	}
	if w := request(h, oidcRequest("GET", "/static/favicon.svg", nil)); w.Code != 401 {
		t.Fatal("static asset authorization changed")
	}
	// Basic/external identity and arbitrary signed form sessions are not OIDC authorization.
	fake := sessionFor(t, g)
	r := protectedRequest("GET", "/", nil)
	r.AddCookie(fake.cookie)
	r.Header.Set("X-PodCairn-User", cfg.OIDCAllowedSubject)
	if w := request(h, r); w.Code != 401 {
		t.Fatal("non-OIDC credential authorized")
	}
	flow, callback := oidcStart(t, h, f)
	if w := request(h, oidcRequest("GET", callback, nil)); w.Code != 401 || f.exchanges.Load() != 0 {
		t.Fatal("callback not browser-bound")
	}
	w := request(h, oidcRequest("GET", callback, nil, flow))
	if w.Code != 303 || w.Header().Get("Location") != "/" || f.exchanges.Load() != 1 {
		t.Fatalf("callback failed: %d exchanges %d", w.Code, f.exchanges.Load())
	}
	c := oidcCookie(t, w, sessionCookie)
	if c.SameSite != http.SameSiteLaxMode || !c.HttpOnly || !c.Secure || c.Path != "/" || c.Domain != "" {
		t.Fatal("authenticated cookie policy")
	}
	r = oidcRequest("GET", "/", nil, c)
	home := request(h, r)
	if home.Code != 200 || !strings.Contains(home.Body.String(), `action="/auth/oidc/logout"`) {
		t.Fatalf("authenticated document %d", home.Code)
	}
	token := g.sessionToken(oidcRequest("GET", "/", nil, c), netip.MustParseAddr("192.0.2.1"), time.Now())
	if token == "" {
		t.Fatal("form session missing")
	}
	if w := request(h, oidcRequest("POST", "/labels", url.Values{"csrf": {token}, "action": {"create"}, "name": {"Synthetic OIDC label"}}, c)); w.Code != 303 {
		t.Fatalf("authenticated archive management failed: %d", w.Code)
	}
	if len(testAdminLabels(t, app.Roots.catalogue, "")) != 1 {
		t.Fatal("OIDC management action was not committed")
	}
	// The provider outage cannot revoke a valid local session or redirect RSS.
	f.offline.Store(true)
	if w := request(h, oidcRequest("GET", "/add", nil, c)); w.Code != 200 {
		t.Fatal("provider outage invalidated local session")
	}
	if w := request(h, oidcRequest("POST", oidcLogoutPath, url.Values{"csrf": {"wrong"}}, c)); w.Code != 403 {
		t.Fatal("logout without CSRF accepted")
	}
	r = oidcRequest("POST", oidcLogoutPath, url.Values{"csrf": {token}}, c)
	r.Header.Set("Origin", "https://other.invalid")
	if w := request(h, r); w.Code != 403 {
		t.Fatal("logout from foreign origin")
	}
	if w := request(h, oidcRequest("GET", oidcLogoutPath, nil, c)); w.Code != 405 {
		t.Fatal("GET logout mutated session")
	}
	r = oidcRequest("POST", oidcLogoutPath, url.Values{"csrf": {token}}, c)
	if w := request(h, r); w.Code != 303 || w.Header().Get("Location") != oidcSignInPath {
		t.Fatal("logout failed")
	}
	if w := request(h, oidcRequest("GET", "/", nil, c)); w.Code != 401 {
		t.Fatal("logout cookie replay accepted")
	}
	if w := request(h, oidcRequest("GET", callback, nil, flow)); w.Code != 401 || f.exchanges.Load() != 1 {
		t.Fatal("callback replay accepted")
	}
	if w := request(h, oidcRequest("GET", oidcLoginPath, nil)); w.Code != 503 || strings.Contains(w.Body.String(), "synthetic-provider-offline") {
		t.Fatal("provider failure not sanitized")
	}
}
func TestOIDCSignedTokenRejections(t *testing.T) {
	f := newOIDCFixture(t, true)
	for _, mode := range []string{"wrong-signature", "wrong-nonce", "wrong-issuer", "wrong-audience", "wrong-azp", "multi-aud", "expired", "future-issued", "wrong-subject", "wrong-group", "bad-group-type", "no-group", "wrong-access-hash", "provider-error", "short-expiry"} {
		t.Run(mode, func(t *testing.T) {
			f.setMode(mode)
			g := oidcGate(t, oidcConfig(t, f), f)
			h := g.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
			flow, callback := oidcStart(t, h, f)
			w := request(h, oidcRequest("GET", callback, nil, flow))
			if mode == "short-expiry" {
				if w.Code != 303 {
					t.Fatalf("valid short token: %d", w.Code)
				}
				c := oidcCookie(t, w, sessionCookie)
				if c.MaxAge > 20 || c.MaxAge < 1 {
					t.Fatal("session exceeds token expiry")
				}
				g.oidc.mu.Lock()
				for k := range g.oidc.sessions {
					g.oidc.sessions[k] = time.Now().Add(-time.Second)
				}
				g.oidc.mu.Unlock()
				if w := request(h, oidcRequest("GET", "/healthz", nil, c)); w.Code != 401 {
					t.Fatal("expired local session accepted")
				}
				return
			}
			if w.Code != 401 || strings.Contains(w.Body.String(), syntheticOIDCSecret) || strings.Contains(w.Body.String(), "synthetic-sensitive-error") {
				t.Fatalf("invalid token status %d", w.Code)
			}
			for _, c := range w.Result().Cookies() {
				if c.Name == sessionCookie && c.MaxAge >= 0 {
					t.Fatal("invalid token obtained session")
				}
			}
		})
	}
}
func TestOIDCAuthorizationPolicies(t *testing.T) {
	f := newOIDCFixture(t, false)
	for _, tc := range []struct {
		name, subject, group, mode string
		allow                      bool
	}{
		{"group-only", "", "archive-admins", "wrong-subject", true},
		{"subject-only", "synthetic-subject", "", "no-group", true},
		{"group-only-denied", "", "archive-admins", "wrong-group", false},
		{"subject-only-denied", "synthetic-subject", "", "wrong-subject", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := oidcConfig(t, f)
			cfg.OIDCAllowedSubject, cfg.OIDCRequiredGroup = tc.subject, tc.group
			f.setMode(tc.mode)
			g := oidcGate(t, cfg, f)
			h := g.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
			flow, callback := oidcStart(t, h, f)
			w := request(h, oidcRequest("GET", callback, nil, flow))
			if !tc.allow {
				if w.Code != 401 {
					t.Fatal("unauthorized identity admitted")
				}
				return
			}
			if w.Code != 303 {
				t.Fatalf("authorized identity denied: %d", w.Code)
			}
			c := oidcCookie(t, w, sessionCookie)
			if request(h, oidcRequest("GET", "/healthz", nil, c)).Code != 204 {
				t.Fatal("authorized session denied")
			}
			// Process restart creates a new key and empty authorization store.
			restarted := oidcGate(t, cfg, f).middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
			if request(restarted, oidcRequest("GET", "/healthz", nil, c)).Code != 401 {
				t.Fatal("session survived restart")
			}
		})
	}
}

func TestOIDCDiscoveryAndCallbackBounds(t *testing.T) {
	f := newOIDCFixture(t, false)
	for _, mode := range []string{"discovery-issuer", "insecure-endpoint", "no-pkce", "redirect-discovery", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			f.setMode(mode)
			g := oidcGate(t, oidcConfig(t, f), f)
			h := g.middleware(http.NotFoundHandler())
			if w := request(h, oidcRequest("GET", oidcLoginPath, nil)); w.Code != 503 || w.Header().Get("Location") != "" {
				t.Fatal("invalid discovery accepted")
			}
		})
	}
	f.setMode("")
	g := oidcGate(t, oidcConfig(t, f), f)
	h := g.middleware(http.NotFoundHandler())
	flow, callback := oidcStart(t, h, f)
	before := f.exchanges.Load()
	// Multiple malformed callbacks never consume the valid transaction.
	for _, p := range []string{callback + "&code=duplicate", callback + "&unknown=x&unknown=y", callback + "&state=duplicate", strings.Replace(callback, oidcCallbackPath, "/auth/oidc/%63allback", 1)} {
		if w := request(h, oidcRequest("GET", p, nil, flow)); w.Code != 401 && w.Code != 400 {
			t.Fatalf("malformed callback accepted: %d", w.Code)
		}
	}
	if f.exchanges.Load() != before {
		t.Fatal("malformed callback reached token endpoint")
	}
	// Fresh gate for concurrent callback admission; race and replay share one flow.
	g = oidcGate(t, oidcConfig(t, f), f)
	h = g.middleware(http.NotFoundHandler())
	flow, callback = oidcStart(t, h, f)
	before = f.exchanges.Load()
	out := make(chan int, 2)
	for range 2 {
		go func() { out <- request(h, oidcRequest("GET", callback, nil, flow)).Code }()
	}
	a, b := <-out, <-out
	if !((a == 303 && b == 401) || (a == 401 && b == 303)) || f.exchanges.Load() != before+1 {
		t.Fatalf("callback claim not atomic: %d %d", a, b)
	}
	// The bounded front-channel state store refuses new work, not silent eviction.
	g = oidcGate(t, oidcConfig(t, f), f)
	h = g.middleware(http.NotFoundHandler())
	g.oidc.mu.Lock()
	for i := range oidcFlowLimit {
		g.oidc.flows[sha256.Sum256([]byte{byte(i)})] = oidcFlow{deadline: time.Now().Add(time.Minute)}
	}
	g.oidc.mu.Unlock()
	before = f.requests.Load()
	if w := request(h, oidcRequest("GET", oidcLoginPath, nil)); w.Code != 429 || f.requests.Load() != before {
		t.Fatal("full flow store was not refused")
	}
	g.oidc.mu.Lock()
	for k, x := range g.oidc.flows {
		x.deadline = time.Now().Add(-time.Second)
		g.oidc.flows[k] = x
	}
	g.oidc.mu.Unlock()
	if w := request(h, oidcRequest("GET", oidcLoginPath, nil)); w.Code != 303 {
		t.Fatal("expired flow state not reclaimed")
	}
}
func TestOIDCDeploymentConfigAndBackup(t *testing.T) {
	f := newOIDCFixture(t, false)
	cfg := oidcConfig(t, f)
	for _, mutate := range []func(*Config){func(c *Config) { c.OIDCIssuer = "http://provider.invalid" }, func(c *Config) { c.OIDCRequiredGroup = ""; c.OIDCAllowedSubject = "" }, func(c *Config) { c.OIDCScopes = "profile" }, func(c *Config) { c.OIDCScopes = "openid offline_access" }, func(c *Config) { c.OIDCAutoLogin = "maybe" }, func(c *Config) { c.OIDCClientSecretFile = "/missing-oidc-secret" }, func(c *Config) { c.ConfigDir = filepath.Dir(c.OIDCClientSecretFile) }, func(c *Config) { c.AuthHashFile = "/old-basic-hash" }} {
		bad := cfg
		mutate(&bad)
		if _, e := managementGate(bad); e == nil {
			t.Fatal("invalid OIDC config accepted")
		}
	}
	catMust(t, os.Chmod(cfg.OIDCClientSecretFile, 0644))
	if _, e := managementGate(cfg); e == nil {
		t.Fatal("public secret file accepted")
	}
	catMust(t, os.Chmod(cfg.OIDCClientSecretFile, 0600))
	cfg.ConfigDir = privateTestDir(t, filepath.Join(t.TempDir(), "config"))
	cfg.MediaDir = privateTestDir(t, filepath.Join(t.TempDir(), "media"))
	cfg.MediaPermissionProfile = "private"
	ctx := t.Context()
	f.offline.Store(true)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	seedCatalogue(t, r.catalogue)
	id := r.id
	catMust(t, r.Close())
	before := f.requests.Load()
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	data, e := os.ReadFile(filepath.Join(backup, "config", settingsName))
	catMust(t, e)
	if strings.Contains(string(data), syntheticOIDCSecret) || strings.Contains(string(data), cfg.OIDCClientSecretFile) || strings.Contains(string(data), cfg.OIDCIssuer) {
		t.Fatal("deployment-only OIDC settings leaked into archive")
	}
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		missing := target
		missing.OIDCClientSecretFile = ""
		if e := restoreArchiveMode(ctx, missing, backup, false, logical); e == nil {
			t.Fatal("restore missing deployment credentials succeeded")
		}
		assertEmptyRestoreTargets(t, target)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		root, saved, e := openConfiguredArchive(ctx, target, false)
		catMust(t, e)
		if saved.ManagementMode != "oidc" {
			t.Fatal("restore lost mode")
		}
		catalogueCount(t, root.catalogue, "episodes", 1)
		catMust(t, root.Close())
	}
	// Ordinary deployment override is the break-glass path, with no reset.
	recovery := cfg
	recovery.ManagementMode = "headless"
	recovery.OIDCClientSecretFile = ""
	recovery.deploymentOverrides = map[string]bool{"MANAGEMENT_MODE": true}
	r, saved, e := openStartupArchive(ctx, recovery, false, false)
	catMust(t, e)
	if r.id != id || saved.ManagementMode != "headless" {
		t.Fatal("recovery altered identity")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	// Explicit Basic recovery must also work during provider outage, without
	// persisting the temporary credential or relaxing the management gate.
	recovery.ManagementMode = "basic"
	recovery.AuthUser = "test"
	recovery.AuthHashFile = filepath.Join(t.TempDir(), "recovery.hash")
	catMust(t, SetPasswordFile(recovery.AuthHashFile, strings.NewReader(envPasswordReplacement)))
	recovery.deploymentOverrides = map[string]bool{"MANAGEMENT_MODE": true, "AUTH_USER": true, "AUTH_HASH_FILE": true}
	r, saved, e = openStartupArchive(ctx, recovery, false, false)
	catMust(t, e)
	if r.id != id || saved.ManagementMode != "basic" {
		t.Fatal("Basic recovery changed binding")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	expectEnvironmentBasic(t, saved, envPasswordReplacement, 200)
	expectEnvironmentBasic(t, saved, "", 401)
	catMust(t, r.Close())
	settings, e := os.ReadFile(filepath.Join(cfg.ConfigDir, settingsName))
	catMust(t, e)
	if !bytes.Equal(settings, data) {
		t.Fatal("temporary Basic recovery persisted settings")
	}
	if f.requests.Load() != before {
		t.Fatal("offline startup/backup contacted provider")
	}
}

func TestOIDCRSSIndependenceAndAutoLogin(t *testing.T) {
	ctx := t.Context()
	roots, _, media := syntheticArchive(t)
	nativeIngestFixture(t, roots, media, 1)
	j, e := nextCatalogueJob(ctx, roots.catalogue, testPodcastID)
	catMust(t, e)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, roots, nativeFixtureClient(audio), j))
	basicGate := newRSSNativeTLS(t, roots)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	basic := basicGate.action(t, manage, "create", "", 200)
	private := issueURLGrant(t, basicGate, testPodcastID, "")
	basicGate.action(t, "/settings/distribution", "enable", "", 303)
	basicGate.action(t, manage, "enable", "", 303)
	f := newOIDCFixture(t, false)
	cfg := oidcConfig(t, f)
	cfg.OIDCAutoLogin = "true"
	g := oidcGate(t, cfg, f)
	g.rss = newRSSDelivery(ctx, roots, cfg.PublicOrigin)
	t.Cleanup(g.rss.stopAndWait)
	h := g.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	if w := request(h, oidcRequest("GET", "/", nil)); w.Code != 303 || w.Header().Get("Location") != oidcLoginPath {
		t.Fatal("automatic login not selected")
	}
	for _, item := range []struct{ method, path string }{{"GET", "/healthz"}, {"GET", "/static/favicon.svg"}, {"GET", "/activity/live"}, {"POST", "/labels"}} {
		if w := request(h, oidcRequest(item.method, item.path, nil)); w.Code != 401 || w.Header().Get("Location") != "" {
			t.Fatal("non-document authentication unexpectedly redirects")
		}
	}
	flow, callback := oidcStart(t, h, f)
	w := request(h, oidcRequest("GET", callback, nil, flow))
	if w.Code != 303 {
		t.Fatalf("login status %d", w.Code)
	}
	session := oidcCookie(t, w, sessionCookie)
	before := f.requests.Load()
	f.offline.Store(true)
	base := "/archive/" + testPodcastID
	// No OIDC session, custom header, identity provider, or consumer redirect is needed.
	for _, tc := range []struct {
		path  string
		basic bool
	}{{base + "/feed.xml", true}, {rssURLPath(private, testPodcastID, "/feed.xml"), false}, {base + "/media/" + j.id, true}, {rssURLPath(private, testPodcastID, "/media/"+j.id), false}} {
		r := oidcRequest("GET", tc.path, nil)
		if tc.basic {
			r.SetBasicAuth(basic.user, basic.secret)
		}
		w := request(h, r)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("independent RSS response %d", w.Code)
		}
		if strings.Contains(tc.path, "/media/") && !bytes.Equal(w.Body.Bytes(), audio) {
			t.Fatal("RSS audio bytes changed")
		}
	}
	for _, p := range []string{base + "/feed.xml", base + "/media/" + j.id} {
		if w := request(h, oidcRequest("GET", p, nil, session)); w.Code != 401 || w.Header().Get("Location") != "" {
			t.Fatal("OIDC session authorized RSS")
		}
	}
	if f.requests.Load() != before {
		t.Fatal("RSS contacted OIDC provider")
	}
	r := oidcRequest("GET", "/", nil)
	r.SetBasicAuth(basic.user, basic.secret)
	if w := request(h, r); w.Code != 303 || w.Header().Get("Location") != oidcLoginPath {
		t.Fatal("RSS credential authorized management")
	}
	// Local logout does not automatically invoke a provider-wide sign-out.
	if w := request(h, oidcRequest("GET", oidcSignInPath, nil)); w.Code != 401 || w.Header().Get("Location") != "" {
		t.Fatal("explicit sign-in page did not suppress automatic login")
	}
}

func TestOIDCReplacementAtCapacity(t *testing.T) {
	f := newOIDCFixture(t, false)
	g := oidcGate(t, oidcConfig(t, f), f)
	h := g.middleware(browserDocumentApp(t).routes())
	old, callback := oidcStart(t, h, f)
	g.oidc.mu.Lock()
	for len(g.oidc.flows) < oidcFlowLimit {
		handle, e := oidcRandom()
		catMust(t, e)
		g.oidc.flows[sha256.Sum256([]byte(handle))] = oidcFlow{deadline: time.Now().Add(time.Minute)}
	}
	g.oidc.mu.Unlock()
	if w := request(h, oidcRequest("GET", oidcLoginPath, nil)); w.Code != 429 {
		t.Fatal("new flow admitted at capacity", w.Code)
	}
	w := request(h, oidcRequest("GET", oidcLoginPath, nil, old))
	if w.Code != 303 {
		t.Fatal("own flow not replaced", w.Code)
	}
	fresh := oidcCookie(t, w, oidcTransactionCookie)
	if fresh.Value == old.Value {
		t.Fatal("transaction handle reused")
	}
	if w := request(h, oidcRequest("GET", callback, nil, old)); w.Code != 401 {
		t.Fatal("old callback accepted", w.Code)
	}
	g.oidc.mu.Lock()
	defer g.oidc.mu.Unlock()
	if len(g.oidc.flows) != oidcFlowLimit {
		t.Fatal("capacity changed", len(g.oidc.flows))
	}
}

func TestOIDCManagementDestination(t *testing.T) {
	for _, raw := range []string{"https://other.invalid/explorer", "//other.invalid/explorer", "/explorer?q=https%3A%2F%2Fother.invalid", "/explorer?token=synthetic-secret", "/explorer?q=music&q=other", "/explorer?q=user%3Apassword%40host", "/auth/oidc/login", "/archive/synthetic/feed.xml", "/podcasts/p-123/verify", "/explorer/../add", "/explorer?q=%0D%0A"} {
		u, e := url.Parse(raw)
		catMust(t, e)
		if got := oidcDestination(u); got != "/" {
			t.Fatalf("unsafe destination accepted: %s", got)
		}
	}
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			f := newOIDCFixture(t, false)
			cfg := oidcConfig(t, f)
			if automatic {
				cfg.OIDCAutoLogin = "true"
			}
			g := oidcGate(t, cfg, f)
			h := g.middleware(browserDocumentApp(t).routes())
			target := "/explorer?q=music&sort=title"
			w := request(h, oidcRequest("GET", target, nil))
			if automatic && (w.Code != 303 || w.Header().Get("Location") != oidcLoginPath) || !automatic && w.Code != 401 {
				t.Fatal(w.Code)
			}
			if strings.Contains(w.Body.String(), "music") {
				t.Fatal("destination leaked into login page")
			}
			pending := oidcCookie(t, w, oidcTransactionCookie)
			flow, callback := oidcStart(t, h, f, pending)
			if w = request(h, oidcRequest("GET", callback, nil, flow)); w.Code != 303 || w.Header().Get("Location") != target {
				t.Fatal(w.Code, w.Header().Get("Location"))
			}
		})
	}
}
