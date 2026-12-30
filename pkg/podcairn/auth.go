package podcairn

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/sys/unix"
)

const (
	maxPasswordBytes   = 1024
	maxHeaderBytes     = 16 << 10
	maxFormBytes       = 32 << 10
	maxImportFormBytes = maxOPMLSize + 32<<10
	maxAuthClients     = 256
)

var errManagementConfig = errors.New("management configuration missing or invalid")

// Fixed, qualified parameters. No attacker-controlled PHC cost or allocation.
type passwordHash struct {
	salt   [16]byte
	digest [32]byte
}

func hashPassword(password []byte, salt []byte) []byte {
	return argon2.IDKey(password, salt, 3, 64*1024, 2, 32)
}

// derivePasswordHash accepts exactly the same bounded password format for
// stdin and environment provisioning. Only the derived verifier survives.
func derivePasswordHash(password []byte) (passwordHash, error) {
	var h passwordHash
	if len(password) < 12 || len(password) > maxPasswordBytes || bytes.ContainsAny(password, "\r\n\x00") {
		return h, errManagementConfig
	}
	if _, err := rand.Read(h.salt[:]); err != nil {
		return h, errManagementConfig
	}
	digest := hashPassword(password, h.salt[:])
	copy(h.digest[:], digest)
	clear(digest)
	return h, nil
}

func readPasswordHash(path string) (passwordHash, error) {
	var h passwordHash
	if !filepath.IsAbs(path) {
		return h, errManagementConfig
	}
	dir, err := openAbsoluteDir(filepath.Dir(path))
	if err != nil {
		return h, errManagementConfig
	}
	defer dir.Close()
	f, err := openRegularAt(dir, filepath.Base(path), unix.O_RDONLY, 0)
	if err != nil {
		return h, errManagementConfig
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Mode().Perm()&0077 != 0 {
		return h, errManagementConfig
	}
	data, err := readBounded(f, 160)
	if err != nil {
		return h, errManagementConfig
	}
	parts := strings.Split(strings.TrimSuffix(string(data), "\n"), ":")
	if len(parts) != 3 || parts[0] != "argon2id-v1" || len(parts[1]) != 32 || len(parts[2]) != 64 {
		return h, errManagementConfig
	}
	if _, err := hex.Decode(h.salt[:], []byte(parts[1])); err != nil {
		return h, errManagementConfig
	}
	if _, err := hex.Decode(h.digest[:], []byte(parts[2])); err != nil {
		return h, errManagementConfig
	}
	return h, nil
}

// SetPasswordFile reads a password from protected stdin, writes a new private
// file exclusively, and never prints the plaintext or the hash. To reset,
// create a different hash file and change the configured file on restart.
func SetPasswordFile(path string, r io.Reader) error {
	if !filepath.IsAbs(path) {
		return errManagementConfig
	}
	password, err := readBounded(r, maxPasswordBytes+1)
	if err != nil {
		return errManagementConfig
	}
	defer clear(password)
	if len(password) > 0 && password[len(password)-1] == '\n' {
		password = password[:len(password)-1]
	}
	h, err := derivePasswordHash(password)
	if err != nil {
		return err
	}
	dir, err := openAbsoluteDir(filepath.Dir(path))
	if err != nil {
		return errManagementConfig
	}
	defer dir.Close()
	name := filepath.Base(path)
	f, err := openRegularAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if errors.Is(err, unix.EEXIST) {
		return errors.Join(errManagementConfig, errOccupied)
	}
	if errors.Is(err, errUnsafePath) && safeComponent(name) && pathExistsAt(dir, name) { // it was made, but can't be used
		return errors.Join(errManagementConfig, keptOutput{name, outputIncomplete})
	}
	if err != nil {
		return errManagementConfig
	}
	_, writeErr := io.WriteString(f, "argon2id-v1:"+hex.EncodeToString(h.salt[:])+":"+hex.EncodeToString(h.digest[:])+"\n")
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil { // a full network drive can say so only at the end
		return errors.Join(errManagementConfig, keptOutput{name, outputIncomplete})
	}
	if syncFolder(dir) != nil {
		return errors.Join(errManagementConfig, keptOutput{name, outputUncertain})
	}
	return nil
}

// PasswordFileDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func PasswordFileDiagnostic(e error) string {
	var kept keptOutput
	errors.As(e, &kept)
	switch {
	case errors.Is(e, errOccupied):
		return "a file with this name exists already and was not replaced; choose another name"
	case kept.state == outputIncomplete:
		return "the password file is there, but may be incomplete; delete it before the next try"
	case kept.state == outputUncertain:
		return "the password file is written completely, but may not outlast a power failure; check the disk"
	}
	return "the password file was not written"
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func (b *tokenBucket) take(now time.Time, capacity, rate float64) bool {
	if b.last.IsZero() {
		b.tokens = capacity
	} else {
		b.tokens = min(capacity, b.tokens+max(0, now.Sub(b.last).Seconds())*rate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type allowance struct{ requests, hashes tokenBucket }
type clientLimit struct {
	allowance
	last  time.Time
	known bool // has signed in
}
type authGate struct {
	rss                           *rssDelivery
	oidc                          *oidcManagement
	mode, user, origin, host      string
	proxy                         netip.Addr
	proxyHost                     *proxyHostTrust
	password                      passwordHash
	cacheKey                      [32]byte
	mu                            sync.Mutex
	clients                       map[netip.Addr]*clientLimit
	lastDenial                    map[string]time.Time
	known, others                 allowance
	requestBurst, requestRate     int
	importFormBytes               int64
	verified                      map[[32]byte]time.Time
	inflight, hashSlots, hashWait chan struct{}
	covers, coverQueue            chan struct{}
	lifecycle                     sync.Mutex
	stopping                      bool
	requestsDone                  sync.WaitGroup
}

func managementGate(cfg Config) (*authGate, error) {
	budgets, err := cfg.budgets.checked()
	if err != nil {
		return nil, err
	}
	if cfg.authPasswordHash != nil && (cfg.ManagementMode != "basic" || cfg.AuthHashFile != "") {
		return nil, errManagementConfig
	}
	if cfg.ManagementMode == "headless" {
		return nil, nil
	}
	if cfg.ManagementMode != "basic" && cfg.ManagementMode != "external" && cfg.ManagementMode != "oidc" {
		return nil, errManagementConfig
	}
	if cfg.ManagementMode != "oidc" && (len(cfg.AuthUser) == 0 || len(cfg.AuthUser) > 128 || strings.ContainsAny(cfg.AuthUser, ":\r\n\x00")) {
		return nil, errManagementConfig
	}
	u, err := url.Parse(cfg.PublicOrigin)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.String() != cfg.PublicOrigin {
		return nil, errManagementConfig
	}
	g := &authGate{importFormBytes: int64(budgets.OPMLBytes) + (32 << 10), mode: cfg.ManagementMode, user: cfg.AuthUser, origin: cfg.PublicOrigin, host: u.Host, clients: make(map[netip.Addr]*clientLimit), verified: make(map[[32]byte]time.Time), inflight: make(chan struct{}, budgets.ManagementRequests), hashSlots: make(chan struct{}, budgets.ManagementHashWorkers), hashWait: make(chan struct{}, 8), covers: make(chan struct{}, max(1, budgets.ManagementRequests/2)), coverQueue: make(chan struct{}, 128)}
	if cfg.TrustedProxyIP != "" && cfg.TrustedProxyHost != "" {
		return nil, errManagementConfig
	}
	if cfg.TrustedProxyIP != "" {
		g.proxy, err = netip.ParseAddr(cfg.TrustedProxyIP)
		if err != nil || g.proxy.Zone() != "" {
			return nil, errManagementConfig
		}
		g.proxy = g.proxy.Unmap()
		if g.proxy.IsUnspecified() || g.proxy.IsMulticast() {
			return nil, errManagementConfig
		}
	}
	if cfg.TrustedProxyHost != "" {
		name, ok := trustedProxyName(cfg.TrustedProxyHost)
		if !ok {
			return nil, errManagementConfig
		}
		g.proxyHost = &proxyHostTrust{name: name}
	}
	if g.proxied() {
		// The peer check applies even to an explicit wildcard listener. The
		// operator must restrict the network and overwrite identity headers.
		host, _, err := net.SplitHostPort(cfg.ListenAddr)
		ip, e := netip.ParseAddr(host)
		if err != nil || e != nil || ip.Zone() != "" || !(ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified()) || cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
			return nil, errManagementConfig
		}
	} else if cfg.ManagementMode == "external" || cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		return nil, errManagementConfig
	}
	if cfg.ManagementMode == "basic" {
		if cfg.authPasswordHash != nil {
			g.password = *cfg.authPasswordHash
		} else {
			g.password, err = readPasswordHash(cfg.AuthHashFile)
			if err != nil {
				return nil, err
			}
		}
	}
	if cfg.ManagementMode == "oidc" {
		if cfg.AuthHashFile != "" {
			return nil, errManagementConfig
		}
		g.oidc, err = newOIDCManagement(cfg)
		if err != nil {
			return nil, err
		}
	}
	if _, err := rand.Read(g.cacheKey[:]); err != nil {
		return nil, errManagementConfig
	}
	return g, nil
}

func singleHeader(h http.Header, name string) (string, bool) {
	v := h.Values(name)
	returnValue := ""
	if len(v) == 1 {
		returnValue = v[0]
	}
	return returnValue, len(v) == 1
}

func (g *authGate) clientReason(r *http.Request) (netip.Addr, string) {
	if !strings.EqualFold(r.Host, g.host) {
		return netip.Addr{}, "host-origin-mismatch"
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, "invalid-peer"
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || peer.Zone() != "" {
		return netip.Addr{}, "invalid-peer"
	}
	peer = peer.Unmap()
	if !g.proxied() {
		if r.TLS == nil {
			return netip.Addr{}, "tls-required"
		}
		return peer, ""
	}
	if !g.trustedProxy(peer) {
		return netip.Addr{}, "untrusted-proxy-peer"
	}
	proto, ok := singleHeader(r.Header, "X-Forwarded-Proto")
	if !ok || proto != "https" {
		return netip.Addr{}, "invalid-forwarded-proto"
	}
	forwarded, ok := singleHeader(r.Header, "X-Forwarded-For")
	if !ok {
		return netip.Addr{}, "invalid-forwarded-client"
	}
	ip, err := netip.ParseAddr(forwarded)
	if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
		return netip.Addr{}, "invalid-forwarded-client"
	}
	return ip.Unmap(), ""
}

// At most one diagnostic per fixed category per minute, independent of
// untrusted input cardinality. No client/host/header values are logged.
func (g *authGate) noteDenial(reason string) {
	if g.logDue(reason, time.Minute) {
		slog.Warn("access to the management pages refused", "reason", reason)
	}
}

const maxLogCategories = 16384 // several per podcast

// logDue admits one diagnostic of a fixed category per interval.
func (g *authGate) logDue(category string, every time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.lastDenial == nil {
		g.lastDenial = make(map[string]time.Time)
	}
	last, seen := g.lastDenial[category]
	if seen && now.Sub(last) < every {
		return false
	}
	if !seen && len(g.lastDenial) >= maxLogCategories {
		oldest := ""
		for name, at := range g.lastDenial {
			if oldest == "" || at.Before(g.lastDenial[oldest]) {
				oldest = name
			}
		}
		delete(g.lastDenial, oldest)
	}
	g.lastDenial[category] = now
	return true
}

// clientOf is what counts as one client: an IPv4 address, or the /64 network
// that a connection with IPv6 is usually given as a whole.
func clientOf(ip netip.Addr) netip.Addr {
	if ip.Is6() {
		if network, e := ip.Prefix(64); e == nil {
			return network.Addr()
		}
	}
	return ip
}

// client returns the entry of an address, with g.mu held. A full table lets go
// of the client that was idle for the longest time, and of one that has signed
// in only if there is no other.
func (g *authGate) client(ip netip.Addr, now time.Time) *clientLimit {
	key := clientOf(ip)
	limit := g.clients[key]
	if limit == nil {
		if len(g.clients) >= maxAuthClients {
			var idle netip.Addr
			var longest *clientLimit
			for k, v := range g.clients {
				if longest == nil || !v.known && longest.known || v.known == longest.known && v.last.Before(longest.last) {
					idle, longest = k, v
				}
			}
			delete(g.clients, idle)
		}
		limit = &clientLimit{}
		g.clients[key] = limit
	}
	limit.last = now
	return limit
}

// admit counts a request, or an attempt to sign in, for its client and then
// for everyone. The client comes first: refused repeats must not use up what
// others share. Clients that have signed in share an allowance of their own.
func (g *authGate) admit(ip netip.Addr, hash bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	limit := g.client(ip, now)
	shared := &g.others
	if limit.known {
		shared = &g.known
	}
	if hash {
		return limit.hashes.take(now, 6, 0.5) && shared.hashes.take(now, 12, 1)
	}
	burst, rate := g.requestBurst, g.requestRate
	if burst == 0 {
		burst, rate = 32, 8
	}
	return limit.requests.take(now, float64(burst), float64(rate)) && shared.requests.take(now, float64(4*burst), float64(4*rate))
}

// signedIn remembers that a client had access, until client makes room for others.
func (g *authGate) signedIn(ip netip.Addr) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.client(ip, time.Now()).known = true
}

func (g *authGate) hasSignedIn(ip netip.Addr) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	limit := g.clients[clientOf(ip)]
	return limit != nil && limit.known
}

func (g *authGate) cached(key [32]byte) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Before(g.verified[key])
}
func (g *authGate) remember(key [32]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for k, expiry := range g.verified {
		if !now.Before(expiry) {
			delete(g.verified, k)
		}
	}
	if len(g.verified) < 32 {
		g.verified[key] = now.Add(time.Minute)
	}
}

func (g *authGate) authorize(r *http.Request, ip netip.Addr) int {
	if g.mode == "oidc" {
		if g.oidc.authorized(r, g, ip) {
			return http.StatusOK
		}
		return http.StatusUnauthorized
	}
	if g.mode == "external" {
		identity, ok := singleHeader(r.Header, "X-PodCairn-User")
		if ok && subtle.ConstantTimeCompare([]byte(identity), []byte(g.user)) == 1 {
			return http.StatusOK
		}
		g.noteDenial("the reverse proxy sent no accepted X-PodCairn-User header; compare it with AUTH_USER")
		return http.StatusUnauthorized
	}
	auth, ok := singleHeader(r.Header, "Authorization")
	if !ok || len(auth) > 2048 {
		return http.StatusUnauthorized
	}
	user, password, ok := r.BasicAuth()
	if !ok || len(user) > 128 || len(password) > maxPasswordBytes {
		return http.StatusUnauthorized
	}
	mac := hmac.New(sha256.New, g.cacheKey[:])
	mac.Write([]byte(auth))
	var key [32]byte
	copy(key[:], mac.Sum(nil))
	if g.cached(key) {
		return http.StatusOK
	}
	if !g.admit(ip, true) {
		return http.StatusTooManyRequests
	}
	select {
	case g.hashWait <- struct{}{}:
		defer func() { <-g.hashWait }()
	default:
		return http.StatusTooManyRequests
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	select {
	case g.hashSlots <- struct{}{}:
		defer func() { <-g.hashSlots }()
	case <-ctx.Done():
		return http.StatusTooManyRequests
	}
	if g.cached(key) {
		return http.StatusOK
	}
	digest := hashPassword([]byte(password), g.password.salt[:])
	defer clear(digest)
	if subtle.ConstantTimeCompare(digest, g.password.digest[:])&subtle.ConstantTimeCompare([]byte(user), []byte(g.user)) != 1 {
		g.noteDenial("wrong username or password")
		return http.StatusUnauthorized
	}
	g.remember(key)
	return http.StatusOK
}

func (g *authGate) sameOrigin(r *http.Request) bool {
	if origin, ok := singleHeader(r.Header, "Origin"); ok {
		return origin == g.origin
	} else if len(r.Header.Values("Origin")) != 0 {
		return false
	}
	ref, ok := singleHeader(r.Header, "Referer")
	if !ok {
		return false
	}
	u, err := url.Parse(ref)
	return err == nil && u.User == nil && u.Scheme+"://"+u.Host == g.origin
}

// browserForm reports whether a person sent a form of this site from a page.
// The page's own script and other clients keep the plain status.
func (g *authGate) browserForm(r *http.Request) bool {
	return r.Method == http.MethodPost && !inlineAction(r) && strings.Contains(r.Header.Get("Accept"), "text/html") && !rssPath(r.URL.Path) && g.sameOrigin(r)
}

func (g *authGate) stopAndWait() {
	g.lifecycle.Lock()
	g.stopping = true
	g.lifecycle.Unlock()
	g.requestsDone.Wait()
}

const sessionCookie = "__Host-podcairn-session"
const sessionTTL = 30 * time.Minute

type csrfContextKey struct{}

type documentSessionKey struct{}

func csrfToken(r *http.Request) string {
	token, _ := r.Context().Value(csrfContextKey{}).(string)
	return token
}

// Signed, bounded form session. Basic or external auth is checked on every
// route. OIDC additionally requires an admitted server-side session. The MAC
// binds nonce and expiry to the configured identity and trusted client.
func (g *authGate) sessionMAC(purpose, payload string, ip netip.Addr) string {
	mac := hmac.New(sha256.New, g.cacheKey[:])
	for _, v := range []string{purpose, g.mode, g.user, g.origin, ip.String(), payload} {
		mac.Write([]byte(v))
		mac.Write([]byte{0})
	}
	return hex.EncodeToString(mac.Sum(nil))
}
func (g *authGate) newSession(ip netip.Addr, now time.Time) (*http.Cookie, string, error) {
	nonce, err := randomName("")
	if err != nil {
		return nil, "", err
	}
	payload := strconv.FormatInt(now.Add(sessionTTL).Unix(), 10) + "." + nonce
	value := payload + "." + g.sessionMAC("session", payload, ip)
	cookie := &http.Cookie{Name: sessionCookie, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL / time.Second)}
	return cookie, g.sessionMAC("form", payload, ip), nil
}
func (g *authGate) sessionToken(r *http.Request, ip netip.Addr, now time.Time) string {
	cookies := r.CookiesNamed(sessionCookie)
	if len(cookies) != 1 || len(cookies[0].Value) > 128 {
		return ""
	}
	parts := strings.Split(cookies[0].Value, ".")
	if len(parts) != 3 || len(parts[1]) != 32 || strings.Trim(parts[1], "0123456789abcdef") != "" {
		return ""
	}
	until, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || until <= now.Unix() || until > now.Add(sessionTTL).Unix() {
		return ""
	}
	payload := parts[0] + "." + parts[1]
	if subtle.ConstantTimeCompare([]byte(parts[2]), []byte(g.sessionMAC("session", payload, ip))) != 1 {
		return ""
	}
	return g.sessionMAC("form", payload, ip)
}

// Only document-capable paths need a provisional session for form rendering.
// The successful HTML renderer, not the path, decides whether to issue it.
// Asset/cover requests must not replace the cookie for a rendered form.
func managementDocument(path string) bool {
	switch path {
	case "/", "/add", "/settings/distribution", "/settings", "/settings/resources", "/settings/storage", "/settings/backups", "/explorer", "/problems", "/storage", "/backup", "/settings/network", "/settings/notifications", "/activity", "/bulk", "/labels":
		return true
	}
	if strings.HasPrefix(path, "/jobs/") || strings.HasPrefix(path, "/subscriptions/after/") {
		return true
	}
	return strings.HasPrefix(path, "/podcasts/") && !strings.HasSuffix(path, "/cover.jpg")
}

// Permit only bounded query strings for explicitly read-only document routes.
// Each handler validates its own complete field vocabulary and duplicates.
func managementReadQuery(r *http.Request) bool {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || len(r.URL.RawQuery) > 8192 {
		return false
	}
	if r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/subscriptions/after/") || r.URL.Path == "/bulk" || r.URL.Path == "/explorer" || r.URL.Path == "/problems" || r.URL.Path == "/storage" || r.URL.Path == "/activity" || r.URL.Path == "/settings/resources" {
		return true
	}
	parts := strings.Split(r.URL.Path, "/")
	return len(parts) == 5 && parts[1] == "podcasts" && strings.HasPrefix(parts[2], "p-") && validRootBinding(strings.TrimPrefix(parts[2], "p-")) && (parts[3] == "episode" || parts[3] == "reconciliation") && validRootBinding(parts[4])
}

// coverTurn keeps the covers of one page from taking every management request.
// They wait in a bounded queue for a share of the requests.
func (g *authGate) coverTurn(ctx context.Context) (func(), bool) {
	select {
	case g.coverQueue <- struct{}{}:
		defer func() { <-g.coverQueue }()
	default:
		return nil, false
	}
	select {
	case g.covers <- struct{}{}:
		return func() { <-g.covers }, true
	case <-ctx.Done():
		return nil, false
	}
}

func (g *authGate) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		// The reserved capability segment must never enter management routing,
		// even in a malformed path that ServeMux might otherwise redirect.
		archive := rssPath(r.URL.Path) || rssPath(path.Clean(r.URL.Path)) || strings.Contains(r.URL.Path, "/url/")
		if archive {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
		}
		// Register the request before admission so shutdown joins every accepted request.
		g.lifecycle.Lock()
		if g.stopping {
			g.lifecycle.Unlock()
			http.Error(w, "PodCairn is stopping.", 503)
			return
		}
		g.requestsDone.Add(1)
		g.lifecycle.Unlock()
		defer g.requestsDone.Done()
		cover := false
		if !archive {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/cover.jpg") {
				ctx, cancel := context.WithTimeout(r.Context(), coverWait)
				defer cancel()
				r, cover = r.WithContext(ctx), true
				release, ok := g.coverTurn(ctx)
				if !ok {
					http.Error(w, "PodCairn is busy. Try again shortly.", http.StatusTooManyRequests)
					return
				}
				defer release()
			}
			select {
			case g.inflight <- struct{}{}:
				defer func() { <-g.inflight }()
			default:
				http.Error(w, "PodCairn is busy. Try again shortly.", http.StatusTooManyRequests)
				return
			}
		}
		size := len(r.Method) + len(r.RequestURI) + len(r.Host) + 32
		for name, values := range r.Header {
			for _, v := range values {
				size += len(name) + len(v) + 4
			}
		}
		if size > maxHeaderBytes {
			http.Error(w, "headers too large", http.StatusRequestHeaderFieldsTooLarge)
			return
		}
		// Establish the trusted transport and client identity before either route family.
		ip, reason := g.clientReason(r)
		if reason != "" {
			g.noteDenial(reason)
			http.Error(w, "This request is not allowed to open the management pages.", http.StatusForbidden)
			return
		}
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		if archive {
			if g.rss == nil {
				http.NotFound(w, r)
				return
			}
			g.rss.serve(w, r, ip)
			return
		}
		// Management rate admission and authentication are independent of RSS grants.
		admitted := g.admit(ip, false)
		for cover && !admitted && r.Context().Err() == nil {
			// A page with many covers exceeds the burst; the rest follow.
			time.Sleep(50 * time.Millisecond)
			admitted = g.admit(ip, false)
		}
		if !admitted {
			http.Error(w, "PodCairn is busy. Try again shortly.", http.StatusTooManyRequests)
			return
		}
		if minimalProbe(r) {
			next.ServeHTTP(w, r)
			return
		}
		if g.oidc != nil && g.oidc.earlyRoute(w, r, g, ip) {
			return
		}
		if status := g.authorize(r, ip); status != http.StatusOK {
			if g.oidc != nil && status == http.StatusUnauthorized && r.Method == http.MethodGet && managementDocument(r.URL.Path) && r.URL.RawPath == "" {
				g.oidc.signIn(w, r, true, g, ip)
				return
			}
			if g.oidc != nil && status == http.StatusUnauthorized && g.browserForm(r) {
				g.oidc.signInAgain(w, r, g, ip)
				return
			}
			if status == http.StatusUnauthorized && g.mode == "basic" {
				w.Header().Set("WWW-Authenticate", `Basic realm="podcairn", charset="UTF-8"`)
			}
			text := http.StatusText(status)
			if g.oidc != nil && status == http.StatusUnauthorized && inlineAction(r) {
				// Shown as a notification beside the button that was used.
				text = "Your session has ended. Reload the page to sign in again."
			}
			http.Error(w, text, status)
			return
		}
		g.signedIn(ip)
		noteSignedIn(w)
		// Validate a POST's authenticated session and origin before reading
		// the bounded form body; the hidden token is checked after parsing.
		token := g.sessionToken(r, ip, time.Now())
		if g.oidc != nil && token == "" {
			if g.browserForm(r) {
				g.oidc.signInAgain(w, r, g, ip)
				return
			}
			http.Error(w, "Your session has ended.", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			if token == "" {
				http.Error(w, "Your session has ended. Reload the page.", http.StatusForbidden)
				return
			}
			if !g.sameOrigin(r) {
				http.Error(w, "Open PodCairn at the HTTPS address set in PUBLIC_ORIGIN.", http.StatusForbidden)
				return
			}
		} else if r.Method == http.MethodGet && token == "" && managementDocument(r.URL.Path) {
			cookie, t, e := g.newSession(ip, time.Now())
			if e != nil {
				http.Error(w, "PodCairn could not start a session. Try again shortly.", 503)
				return
			}
			// Keep the cookie provisional until a document renders successfully.
			// Plain status, errors and redirects must not issue a session.
			r = r.WithContext(context.WithValue(r.Context(), documentSessionKey{}, cookie))
			token = t
		}
		r = r.WithContext(context.WithValue(r.Context(), csrfContextKey{}, token))
		if token != "" {
			r = r.WithContext(context.WithValue(r.Context(), confirmationKey{}, g.sessionMAC("confirmation", token, ip)))
		}
		r = withBrowserTheme(r)
		// All forwarded/credential headers terminate here; handlers never trust
		// or echo them. Host/origin and identity were already checked.
		for name := range r.Header {
			if strings.HasPrefix(strings.ToLower(name), "x-forwarded-") || strings.EqualFold(name, "Forwarded") || strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "X-PodCairn-User") {
				r.Header.Del(name)
			}
		}
		// Only authenticated, sanitized requests reach query and form admission.
		if r.URL.RawQuery != "" && !managementReadQuery(r) {
			http.Error(w, badRequestText, http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost {
			// Session and origin were already checked above.
			limit := int64(maxFormBytes)
			if r.URL.Path == "/opml/import" {
				limit = g.importFormBytes
				if limit == 0 {
					limit = maxImportFormBytes
				}
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit+1)
			body, readErr := readBounded(r.Body, limit)
			if readErr != nil {
				http.Error(w, "The submitted data is too large or incomplete.", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			var err error
			if r.URL.Path == "/opml/import" {
				err = r.ParseMultipartForm(limit)
				if r.MultipartForm != nil {
					defer r.MultipartForm.RemoveAll()
				}
			} else {
				err = r.ParseForm()
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					http.Error(w, "The submitted data is too large.", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, badRequestText, http.StatusBadRequest)
				}
				return
			}
			if len(r.PostForm["csrf"]) != 1 || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(token)) != 1 {
				http.Error(w, "This page was opened too long ago or in an earlier session. Reload it, then try again.", http.StatusForbidden)
				return
			}
		} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if g.oidc != nil && r.URL.Path == oidcLogoutPath {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			g.oidc.logout(w, token)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Bound accepted connections before net/http creates handler goroutines.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}
type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{Conn: conn, release: func() { <-l.slots }}, nil
		default:
			_ = conn.Close()
		}
	}
}
