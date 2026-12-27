package podcairn

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/sys/unix"
)

const (
	oidcPrefix            = "/auth/oidc/"
	oidcLoginPath         = oidcPrefix + "login"
	oidcSignInPath        = oidcPrefix + "sign-in"
	oidcCallbackPath      = oidcPrefix + "callback"
	oidcLogoutPath        = oidcPrefix + "logout"
	oidcTransactionCookie = "__Host-podcairn-oidc-flow"
	oidcTransactionTTL    = 5 * time.Minute
	oidcFlowLimit         = 64
	oidcClientFlowLimit   = 16
	oidcSessionLimit      = 64
	oidcResponseLimit     = 512 << 10
)

// Only the explicitly configured provider is trusted. The separate client
// must not inherit the public-feed fetcher's private-address restrictions or
// its redirect behavior: local IdPs are legitimate, redirects are not needed.
// Even detached JWKS fetches retain the same network/time/size admission.
type oidcTransport struct {
	base  http.RoundTripper
	slots chan struct{}
}

func (t *oidcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !oidcHTTPS(r.URL.String()) {
		return nil, errors.New("provider endpoint is not plain HTTPS")
	}
	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	default:
		return nil, errors.New("too many provider requests at once")
	}
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		// The original error can contain addresses; keep only its category.
		return nil, errors.New(oidcTransportReason(err))
	}
	defer resp.Body.Close()
	if resp.ContentLength > oidcResponseLimit {
		return nil, errors.New("provider response too large or truncated")
	}
	raw, err := readBounded(resp.Body, oidcResponseLimit)
	if err != nil {
		return nil, errors.New("provider response too large or truncated")
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}
func oidcHTTPS(raw string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\t\\\x00") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery && u.Opaque == "" && u.String() == raw
}
func oidcText(s string, max int) bool {
	return len(s) > 0 && len(s) <= max && utf8.ValidString(s) && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}
func readOIDCSecret(cfg Config) (string, error) {
	p := cfg.OIDCClientSecretFile
	// Deployment credentials are not archive-owned objects and must not enter
	// the archive's portable configuration or media backup.
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || cfg.ConfigDir != "" && pathWithin(cfg.ConfigDir, p) || cfg.MediaDir != "" && pathWithin(cfg.MediaDir, p) {
		return "", errManagementConfig
	}
	d, e := openAbsoluteDir(filepath.Dir(p))
	if e != nil {
		return "", errManagementConfig
	}
	defer d.Close()
	f, e := openRegularAt(d, filepath.Base(p), unix.O_RDONLY, 0)
	if e != nil {
		return "", errManagementConfig
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Mode().Perm()&0077 != 0 {
		return "", errManagementConfig
	}
	raw, e := readBounded(f, 4097)
	if e != nil {
		return "", errManagementConfig
	}
	defer clear(raw)
	secret := strings.TrimSuffix(string(raw), "\n")
	if !oidcText(secret, 4096) {
		return "", errManagementConfig
	}
	return secret, nil
}

type oidcFlow struct {
	state, nonce, verifier, destination string
	client                              netip.Addr
	deadline                            time.Time
	oauth                               oauth2.Config
	verify                              *oidc.IDTokenVerifier
}
type oidcManagement struct {
	issuer, clientID, secret, subject, groupClaim, group, name, origin string
	scopes                                                             []string
	auto                                                               bool
	client                                                             *http.Client
	page                                                               *template.Template
	mu                                                                 sync.Mutex
	flows                                                              map[[32]byte]oidcFlow
	sessions                                                           map[[32]byte]time.Time // keyed by digest of existing signed form token
	slots                                                              chan struct{}
}

func newOIDCManagement(cfg Config) (*oidcManagement, error) {
	if !oidcHTTPS(cfg.OIDCIssuer) || !oidcText(cfg.OIDCClientID, 256) || cfg.OIDCAllowedSubject == "" && cfg.OIDCRequiredGroup == "" || cfg.OIDCAllowedSubject != "" && !oidcText(cfg.OIDCAllowedSubject, 255) || cfg.OIDCRequiredGroup != "" && !oidcText(cfg.OIDCRequiredGroup, 256) {
		return nil, errManagementConfig
	}
	groupClaim := cfg.OIDCGroupClaim
	if groupClaim == "" {
		groupClaim = "groups"
	}
	if !oidcText(groupClaim, 128) {
		return nil, errManagementConfig
	}
	name := cfg.OIDCProviderName
	if name == "" {
		name = "OpenID Connect"
	}
	if !oidcText(name, 80) {
		return nil, errManagementConfig
	}
	if cfg.OIDCAutoLogin != "" && cfg.OIDCAutoLogin != "false" && cfg.OIDCAutoLogin != "true" {
		return nil, errManagementConfig
	}
	scopes := strings.Fields(cfg.OIDCScopes)
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile"}
	}
	if len(scopes) > 8 || !slices.Contains(scopes, "openid") {
		return nil, errManagementConfig
	}
	seen := map[string]bool{}
	for _, s := range scopes {
		if len(s) > 128 || s == "offline_access" || seen[s] || strings.IndexFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) >= 0 {
			return nil, errManagementConfig
		}
		seen[s] = true
	}
	secret, err := readOIDCSecret(cfg)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, TLSHandshakeTimeout: 2 * time.Second, ResponseHeaderTimeout: 3 * time.Second, MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 2, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: true}
	client := &http.Client{Transport: &oidcTransport{base: transport, slots: make(chan struct{}, 2)}, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	css := embeddedPageStyles()
	// The sign-in page has no management session. Embed the trusted, fixed
	// application icon just as we embed its styles; keep all static routes
	// subject to their existing authorization policy.
	icon, err := staticFiles.ReadFile("static/favicon.svg")
	if err != nil {
		return nil, err
	}
	page := template.Must(template.New("oidc_login.html").Funcs(template.FuncMap{
		"pageStyles": func() template.CSS { return css },
		"brandIcon":  func() template.HTML { return template.HTML(icon) },
	}).ParseFS(templateFiles, "templates/oidc_login.html"))
	return &oidcManagement{issuer: cfg.OIDCIssuer, clientID: cfg.OIDCClientID, secret: secret, subject: cfg.OIDCAllowedSubject, groupClaim: groupClaim, group: cfg.OIDCRequiredGroup, name: name, origin: cfg.PublicOrigin, scopes: scopes, auto: cfg.OIDCAutoLogin == "true", client: client, page: page, flows: make(map[[32]byte]oidcFlow), sessions: make(map[[32]byte]time.Time), slots: make(chan struct{}, 2)}, nil
}
func oidcRandom() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func oidcEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func oidcHandle(s string) bool {
	b, e := base64.RawURLEncoding.Strict().DecodeString(s)
	return e == nil && len(b) == 32 && len(s) == 43
}
func (o *oidcManagement) sweep(now time.Time) {
	for k, f := range o.flows {
		if !now.Before(f.deadline) {
			delete(o.flows, k)
		}
	}
	for k, until := range o.sessions {
		if !now.Before(until) {
			delete(o.sessions, k)
		}
	}
}

// room reports, with o.mu held, whether a client can open one more sign-in.
// One client can't open them all, and there is some more room for those that
// have signed in before.
func (o *oidcManagement) room(client netip.Addr, known bool) bool {
	limit, own := oidcFlowLimit, 0
	if known {
		limit += oidcClientFlowLimit
	}
	for _, f := range o.flows {
		if f.client == client {
			own++
		}
	}
	return own < oidcClientFlowLimit && len(o.flows) < limit
}
func (o *oidcManagement) authorized(r *http.Request, g *authGate, ip netip.Addr) bool {
	token := g.sessionToken(r, ip, time.Now())
	if token == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return time.Now().Before(o.sessions[sha256.Sum256([]byte(token))])
}
func expireOIDCCookie(w http.ResponseWriter, name string, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: "/", Secure: true, HttpOnly: true, SameSite: sameSite, MaxAge: -1})
}
func (o *oidcManagement) logout(w http.ResponseWriter, token string) {
	o.mu.Lock()
	delete(o.sessions, sha256.Sum256([]byte(token)))
	o.mu.Unlock()
	expireOIDCCookie(w, sessionCookie, http.SameSiteLaxMode)
	expireOIDCCookie(w, oidcTransactionCookie, http.SameSiteLaxMode)
	w.Header().Set("Location", oidcSignInPath)
	w.WriteHeader(http.StatusSeeOther)
}
func (o *oidcManagement) show(w http.ResponseWriter, r *http.Request, status int, message string) {
	var buf bytes.Buffer
	if o.page.Execute(&buf, struct{ Provider, Message, Theme string }{o.name, message, browserTheme(r)}) != nil {
		http.Error(w, "Signing in is not possible at the moment. Try again shortly.", 503)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// The return target is never supplied by the provider or reflected into the
// sign-in page. Restrict it to registered, read-only management documents and
// their bounded local query vocabulary. Unrecognized targets return home.
func oidcDestination(u *url.URL) string {
	if u == nil {
		return "/"
	}
	// Require a local hierarchical URL, then its canonical bounded path.
	if u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawPath != "" || u.ForceQuery {
		return "/"
	}
	if len(u.RequestURI()) > 2048 || path.Clean(u.Path) != u.Path || strings.ContainsAny(u.Path, "\\%\r\n\x00") {
		return "/"
	}
	p := strings.Split(u.Path, "/")
	public := func(s string) bool {
		return strings.HasPrefix(s, "p-") && validRootBinding(strings.TrimPrefix(s, "p-"))
	}
	// This allowlist is intentionally narrower than managementDocument.
	allowed := false
	if slices.Contains([]string{"/", "/add", "/settings/distribution", "/settings", "/settings/resources", "/settings/storage", "/settings/backups", "/settings/network", "/explorer", "/problems", "/storage", "/backup", "/settings/notifications", "/activity", "/bulk", "/labels"}, u.Path) {
		allowed = true
	}
	if len(p) == 3 && p[1] == "jobs" && validRootBinding(p[2]) {
		allowed = true
	}
	if len(p) == 4 && p[1] == "subscriptions" && p[2] == "after" && public(p[3]) {
		allowed = true
	}
	if len(p) >= 3 && p[1] == "podcasts" && public(p[2]) {
		switch len(p) {
		case 3:
			allowed = true
		case 4:
			allowed = slices.Contains([]string{"labels", "distribution", "filters"}, p[3])
		case 5:
			allowed = slices.Contains([]string{"episode", "repair", "requalify"}, p[3]) && validRootBinding(p[4])
		case 6:
			allowed = p[3] == "episodes" && p[4] == "after" && validRootBinding(p[5])
		}
	}
	if !allowed {
		return "/"
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		return "/"
	}
	if len(q) == 0 {
		return u.Path
	}
	// Free text is accepted only as an explorer search, without URL or
	// credential syntax. Nested explorer return queries are checked identically.
	explorer := func(v url.Values) bool {
		f, e := parseExplorer(v)
		if e != nil {
			return false
		}
		return strings.IndexFunc(f.Query, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune(" -_.'", r)
		}) < 0
	}
	if u.Path == "/explorer" {
		if !explorer(q) {
			return "/"
		}
		return u.RequestURI()
	}
	for k, v := range q {
		if len(v) != 1 {
			return "/"
		}
		ok := false
		switch {
		case u.Path == "/" || strings.HasPrefix(u.Path, "/subscriptions/after/"):
			ok = k == "label" && validLabelFilter(v[0])
		case u.Path == "/bulk":
			ok = k == "label" && validLabelFilter(v[0]) || k == "after" && validRootBinding(v[0])
		case u.Path == "/activity":
			ok = k == "after" && validRootBinding(v[0])
		case u.Path == "/problems":
			_, offsetErr := parseProblemOffset(v[0])
			_, _, validAfter := parseProblemAfter(v[0])
			ok = k == "label" && validLabelFilter(v[0]) || k == "after" && validAfter || k == "archive" && public(v[0]) || k == "offset" && offsetErr == nil
			if k == "issue" {
				for _, c := range problemCategories {
					ok = ok || c.Key == v[0]
				}
			}
		case u.Path == "/storage":
			n, e := strconv.ParseInt(v[0], 10, 64)
			ok = k == "sort" && slices.Contains([]string{"total", "audio", "companions", "episodes"}, v[0]) || k == "after" && validRootBinding(v[0]) || k == "bytes" && e == nil && n >= 0
		case len(p) == 5 && p[1] == "podcasts" && p[3] == "episode":
			ok = (k == "after" || k == "asset") && validCompanionID(v[0])
			if k == "return" {
				nested, e := url.ParseQuery(v[0])
				ok = e == nil && explorer(nested)
			}
		}
		if !ok {
			return "/"
		}
	}
	return u.RequestURI()
}

func oidcPriorFlow(r *http.Request) [32]byte {
	if c := r.CookiesNamed(oidcTransactionCookie); len(c) == 1 && oidcHandle(c[0].Value) {
		return sha256.Sum256([]byte(c[0].Value))
	}
	return [32]byte{}
}
func setOIDCFlowCookie(w http.ResponseWriter, handle string) {
	http.SetCookie(w, &http.Cookie{Name: oidcTransactionCookie, Value: handle, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(oidcTransactionTTL / time.Second)})
}
func (o *oidcManagement) signIn(w http.ResponseWriter, r *http.Request, auto bool, g *authGate, ip netip.Addr) {
	o.signInFor(w, r, oidcDestination(r.URL), "", auto, g, ip)
}

// signInAgain answers a form that was sent after the session had ended. The
// submission is dropped, never replayed: signing in leads back to its page.
func (o *oidcManagement) signInAgain(w http.ResponseWriter, r *http.Request, g *authGate, ip netip.Addr) {
	o.signInFor(w, r, formPage(r), "Your session has ended, so nothing was changed. Sign in, then try again.", true, g, ip)
}

func (o *oidcManagement) signInFor(w http.ResponseWriter, r *http.Request, destination, message string, auto bool, g *authGate, ip netip.Addr) {
	if destination != "/" && !g.admit(ip, true) {
		o.show(w, r, 429, "Too many sign-ins are open at the moment. Try again shortly.")
		return
	}
	previous := oidcPriorFlow(r)
	client, known := clientOf(ip), g.hasSignedIn(ip)
	// The pre-login destination shares the same global bound and expiry as
	// active authorization transactions. It has no valid OAuth state yet.
	o.mu.Lock()
	o.sweep(time.Now())
	_, replacing := o.flows[previous]
	if destination != "/" && (replacing || o.room(client, known)) {
		if handle, e := oidcRandom(); e == nil {
			if replacing {
				delete(o.flows, previous)
			}
			o.flows[sha256.Sum256([]byte(handle))] = oidcFlow{client: client, destination: destination, deadline: time.Now().Add(oidcTransactionTTL)}
			setOIDCFlowCookie(w, handle)
		}
	} else if replacing {
		delete(o.flows, previous)
		expireOIDCCookie(w, oidcTransactionCookie, http.SameSiteLaxMode)
	}
	o.mu.Unlock()
	if auto && o.auto {
		w.Header().Set("Location", oidcLoginPath)
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	o.show(w, r, http.StatusUnauthorized, message)
}
func (o *oidcManagement) earlyRoute(w http.ResponseWriter, r *http.Request, g *authGate, ip netip.Addr) bool {
	p := r.URL.Path
	if !strings.HasPrefix(p, oidcPrefix) && !strings.HasPrefix(path.Clean(p), oidcPrefix) {
		return false
	}
	if r.URL.RawPath != "" || path.Clean(p) != p || r.URL.ForceQuery || r.URL.Fragment != "" || p != oidcCallbackPath && r.URL.RawQuery != "" {
		http.Error(w, badRequestText, 400)
		return true
	}
	if p == oidcLogoutPath {
		return false
	} // normal authorized POST + CSRF gate
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return true
	}
	switch p {
	case oidcSignInPath:
		o.signIn(w, r, false, g, ip)
	case oidcLoginPath, oidcCallbackPath:
		if p == oidcLoginPath && o.authorized(r, g, ip) {
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusSeeOther)
			return true
		}
		if !g.admit(ip, true) {
			http.Error(w, "PodCairn is busy. Try again shortly.", 429)
			return true
		}
		select {
		case o.slots <- struct{}{}:
			defer func() { <-o.slots }()
		default:
			http.Error(w, "PodCairn is busy. Try again shortly.", 429)
			return true
		}
		// Keep the entire front-channel request inside the server write deadline.
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		ctx = oidc.ClientContext(ctx, o.client)
		if p == oidcLoginPath {
			o.begin(w, r.WithContext(ctx), g, ip)
		} else {
			o.callback(w, r.WithContext(ctx), g, ip)
		}
	default:
		http.NotFound(w, r)
	}
	return true
}
func (o *oidcManagement) begin(w http.ResponseWriter, r *http.Request, g *authGate, ip netip.Addr) {
	now := time.Now()
	client, known := clientOf(ip), g.hasSignedIn(ip)
	previous := oidcPriorFlow(r)
	o.mu.Lock()
	o.sweep(now)
	_, replacing := o.flows[previous]
	full := !replacing && !o.room(client, known)
	o.mu.Unlock()
	if full {
		o.show(w, r, 429, "Too many sign-ins are open at the moment. Try again shortly.")
		return
	}
	provider, err := oidc.NewProvider(r.Context(), o.issuer)
	if err != nil {
		g.noteSignIn(oidcDiscoveryRefusal(err))
		o.show(w, r, 503, "The identity provider can’t be reached. Archiving and private RSS go on as usual.")
		return
	}
	var meta struct {
		JWKS        string   `json:"jwks_uri"`
		AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
		Challenges  []string `json:"code_challenge_methods_supported"`
	}
	endpoint := provider.Endpoint()
	if provider.Claims(&meta) != nil || !oidcHTTPS(meta.JWKS) || !oidcHTTPS(endpoint.AuthURL) || !oidcHTTPS(endpoint.TokenURL) || len(meta.Challenges) > 0 && !slices.Contains(meta.Challenges, "S256") {
		g.noteSignIn(oidcRefusal{oidcStageDiscovery, "the provider's endpoints or PKCE method are not supported", "the provider must publish HTTPS authorization, token and key endpoints and support PKCE with S256"})
		o.show(w, r, 503, "PodCairn can’t use the settings of the identity provider. The log names the reason.")
		return
	}
	endpoint.AuthStyle = oauth2.AuthStyleInHeader
	if len(meta.AuthMethods) > 0 && !slices.Contains(meta.AuthMethods, "client_secret_basic") {
		if !slices.Contains(meta.AuthMethods, "client_secret_post") {
			g.noteSignIn(oidcRefusal{oidcStageDiscovery, "no supported client authentication method", "allow client_secret_basic or client_secret_post for this client at the provider"})
			o.show(w, r, 503, "PodCairn can’t use the settings of the identity provider. The log names the reason.")
			return
		}
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	handle, e1 := oidcRandom()
	state, e2 := oidcRandom()
	nonce, e3 := oidcRandom()
	verifier, e4 := oidcRandom()
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
		o.show(w, r, 503, "Signing in is not possible at the moment. The log names the reason.")
		return
	}
	f := oidcFlow{client: client, state: state, nonce: nonce, verifier: verifier, deadline: time.Now().Add(oidcTransactionTTL), oauth: oauth2.Config{ClientID: o.clientID, ClientSecret: o.secret, Endpoint: endpoint, RedirectURL: o.origin + oidcCallbackPath, Scopes: o.scopes}, verify: provider.Verifier(&oidc.Config{ClientID: o.clientID})}
	o.mu.Lock()
	o.sweep(time.Now())
	prior, replacing := o.flows[previous]
	if !replacing && !o.room(client, known) {
		o.mu.Unlock()
		o.show(w, r, 429, "Too many sign-ins are open at the moment. Try again shortly.")
		return
	}
	// Replace only this browser's prior transaction.
	if replacing {
		f.destination = prior.destination
		delete(o.flows, previous)
	}
	o.flows[sha256.Sum256([]byte(handle))] = f
	o.mu.Unlock()
	setOIDCFlowCookie(w, handle)
	w.Header().Set("Location", f.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)))
	w.WriteHeader(http.StatusSeeOther)
}
func (o *oidcManagement) callback(w http.ResponseWriter, r *http.Request, g *authGate, ip netip.Addr) {
	// Validate the entire query before any exchange; no query values are
	// echoed or logged.
	deny := func(why oidcRefusal) {
		g.noteSignIn(why)
		o.show(w, r, 401, "The sign-in was refused or took too long. Start it again.")
	}
	malformed := oidcRefusal{oidcStageCallback, "unexpected callback parameters", "check that only the provider and the reverse proxy change this address, and that OIDC_ISSUER matches the provider"}
	if len(r.URL.RawQuery) > 8192 {
		deny(malformed)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		deny(malformed)
		return
	}
	// A repeated parameter is refused; one that is not known here is ignored,
	// as the protocol requires (RFC 6749, section 4.1.2).
	for _, v := range q {
		if len(v) != 1 {
			deny(malformed)
			return
		}
	}
	if !oidcHandle(q.Get("state")) || q.Has("iss") && q.Get("iss") != o.issuer {
		deny(malformed)
		return
	}
	unknown := oidcRefusal{oidcStageCallback, "no matching sign-in was started in this browser, or it expired or was already used", "start again at PUBLIC_ORIGIN within five minutes, with cookies allowed; a restart also ends open sign-ins"}
	c := r.CookiesNamed(oidcTransactionCookie)
	if len(c) != 1 || !oidcHandle(c[0].Value) {
		deny(unknown)
		return
	}
	key := sha256.Sum256([]byte(c[0].Value))
	o.mu.Lock()
	o.sweep(time.Now())
	f, ok := o.flows[key]
	if ok && oidcEqual(f.state, q.Get("state")) {
		delete(o.flows, key)
	} else {
		ok = false
	}
	o.mu.Unlock()
	if !ok {
		deny(unknown)
		return
	}
	expireOIDCCookie(w, oidcTransactionCookie, http.SameSiteLaxMode)
	if q.Has("error") || q.Has("error_description") || q.Has("error_uri") || !oidcText(q.Get("code"), 4096) {
		deny(oidcProviderRefusal(q.Get("error")))
		return
	}
	token, err := f.oauth.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(f.verifier))
	if err != nil {
		deny(oidcExchangeRefusal(err))
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok || len(raw) > 64<<10 {
		deny(oidcRefusal{oidcStageParsing, "the token response has no usable ID token", "keep openid in OIDC_SCOPES and allow it for this client at the provider"})
		return
	}
	id, err := f.verify.Verify(r.Context(), raw)
	if err != nil {
		deny(oidcVerifyRefusal(err))
		return
	}
	if why, ok := o.acceptID(id, f, token.AccessToken); !ok {
		deny(why)
		return
	}
	now := time.Now()
	until := minTime(now.Add(sessionTTL), id.Expiry)
	if !now.Before(until) {
		deny(oidcRefusal{oidcStageTime, "the ID token has expired", "synchronize the clocks of this host and the provider, and check the provider's token lifetime"})
		return
	}
	cookie, form, err := g.newSession(ip, now)
	if err != nil {
		g.noteSignIn(oidcRefusal{oidcStageSession, "no session could be created", "restart the service if this repeats"})
		o.show(w, r, 503, "Signing in is not possible at the moment. The log names the reason.")
		return
	}
	// Existing form token is bound to the exact browser cookie, IP, mode,
	// origin and process key. Only an OIDC-validated session is authorized.
	o.mu.Lock()
	o.sweep(now)
	old := g.sessionToken(r, ip, now)
	if old != "" {
		delete(o.sessions, sha256.Sum256([]byte(old)))
	}
	if len(o.sessions) >= oidcSessionLimit {
		o.mu.Unlock()
		g.noteSignIn(oidcRefusal{oidcStageSession, "too many active sessions", "sign out elsewhere or wait until older sessions end"})
		o.show(w, r, 429, "Too many active sessions. Try again shortly.")
		return
	}
	o.sessions[sha256.Sum256([]byte(form))] = until
	o.mu.Unlock()
	slog.Info("signed in through the identity provider", "session", until.Sub(now).Round(time.Second).String())
	// Lax is required for the top-level cross-site callback redirect to the
	// application. All unsafe operations still require the existing Origin
	// and CSRF checks.
	cookie.SameSite = http.SameSiteLaxMode
	cookie.MaxAge = max(1, int(until.Sub(now)/time.Second))
	http.SetCookie(w, cookie)
	destination := "/"
	if u, e := url.Parse(f.destination); e == nil {
		destination = oidcDestination(u)
	}
	w.Header().Set("Location", destination)
	w.WriteHeader(http.StatusSeeOther)
}
func (o *oidcManagement) acceptID(id *oidc.IDToken, f oidcFlow, accessToken string) (oidcRefusal, bool) {
	refuse := func(stage, reason, action string) (oidcRefusal, bool) {
		return oidcRefusal{stage, reason, action}, false
	}
	now := time.Now()
	switch {
	case id == nil || !oidcText(id.Subject, 255):
		return refuse(oidcStageParsing, "the ID token has no usable subject", "check the subject mode of this application at the provider")
	case id.Issuer != o.issuer:
		return refuse(oidcStageIssuer, "the ID token names a different issuer", "set OIDC_ISSUER to the issuer the provider puts into its tokens, including a trailing slash")
	case !oidcEqual(id.Nonce, f.nonce):
		return refuse(oidcStageNonce, "the ID token does not belong to this sign-in", "start a new sign-in; if it repeats, the provider does not return the nonce")
	case id.IssuedAt.IsZero() || id.IssuedAt.After(now.Add(time.Minute)) || id.IssuedAt.Before(now.Add(-oidcTransactionTTL-time.Minute)):
		return refuse(oidcStageTime, "the ID token's issue time is missing or too far from this host's clock", "synchronize the clocks of this host and the provider")
	case !id.Expiry.After(now):
		return refuse(oidcStageTime, "the ID token has expired", "synchronize the clocks of this host and the provider, and check the provider's token lifetime")
	}
	var claims map[string]json.RawMessage
	if id.Claims(&claims) != nil {
		return refuse(oidcStageParsing, "the ID token's claims are not readable", "check this application's claim mappings at the provider")
	}
	// The verifier validates membership of audience; enforce authorized party
	// as well, including multi-audience tokens. No unsigned UserInfo claims.
	if raw, ok := claims["azp"]; ok {
		var party string
		if json.Unmarshal(raw, &party) != nil || party != o.clientID {
			return refuse(oidcStageAudience, "the ID token was issued to another client", "check OIDC_CLIENT_ID")
		}
	} else if len(id.Audience) != 1 {
		return refuse(oidcStageAudience, "the ID token has several audiences and no authorized party", "limit the audience to this client at the provider")
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(accessToken) != nil {
		return refuse(oidcStageSignature, "the access token does not belong to the ID token", "look at the provider's own log for this sign-in")
	}
	if o.subject != "" && !oidcEqual(o.subject, id.Subject) {
		return refuse(oidcStageAuthorize, "the signed-in account is not the allowed subject", "compare OIDC_ALLOWED_SUBJECT with the subject the provider sends for this account")
	}
	if o.group != "" {
		raw, present := claims[o.groupClaim]
		if !present {
			return refuse(oidcStageAuthorize, "the ID token has no group claim", "include the group claim named by OIDC_GROUP_CLAIM in the ID token at the provider, and its scope in OIDC_SCOPES")
		}
		var groups []string
		if json.Unmarshal(raw, &groups) != nil {
			return refuse(oidcStageAuthorize, "the group claim is not a list of names", "check the group mapping at the provider")
		}
		if !slices.Contains(groups, o.group) {
			same := func(v string) bool {
				return strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), strings.Trim(strings.TrimSpace(o.group), `"'`))
			}
			if slices.ContainsFunc(groups, same) {
				return refuse(oidcStageAuthorize, "the required group differs from the account's group only in upper and lower case, spaces or quotes", "write OIDC_REQUIRED_GROUP exactly as the provider does")
			}
			return refuse(oidcStageAuthorize, "the signed-in account is not in the required group", "add the account to the group, or correct OIDC_REQUIRED_GROUP")
		}
	}
	return oidcRefusal{}, true
}
