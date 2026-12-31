package podcairn

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Only the fixture remaps an already checked synthetic public address to an
// isolated TLS server. Production uses actual DNS and literal-peer checks.
type notificationFixtureConn struct {
	net.Conn
	peer *net.TCPAddr
}

func (c notificationFixtureConn) RemoteAddr() net.Addr { return c.peer }

func TestNotificationDestinationValidation(t *testing.T) {
	valid := notificationDestination{"gotify", "https://EXAMPLE.COM:443/gotify/message", "synthetic-key"}
	got, e := normalizeNotificationDestination(valid)
	if e != nil || got.Endpoint != "https://example.com/gotify/message" {
		t.Fatal(got, e)
	}
	valid.Endpoint = "https://example.com:8443/message"
	if got, e = normalizeNotificationDestination(valid); e != nil || got.Endpoint != valid.Endpoint {
		t.Fatal(got, e)
	}
	for _, u := range []string{"http://example.com/message", "https://example.com/message?token=x", "https://example.com/message?", "https://example.com/message#", "https://user@example.com/message", "https://127.0.0.1/message", "https://example.com/a/../message", "https://example.com/a//message", "https://example.com/%6dessage", "https://example.com/message/", "https://example.com:0443/message", "https://example.com/other", "https://example.com:0/message", "https://example.com/message\n"} {
		d := valid
		d.Endpoint = u
		if _, e := normalizeNotificationDestination(d); e == nil {
			t.Errorf("accepted %q", u)
		}
	}
	for _, key := range []string{"", "x\ny", "x y", "x\u0085y", strings.Repeat("a", 1025)} {
		d := valid
		d.Token = key
		if _, e := normalizeNotificationDestination(d); e == nil {
			t.Error("accepted bad key")
		}
	}
	for _, u := range []string{"https://example.com/a/b", "https://example.com/a.b", "https://example.com/" + strings.Repeat("x", 65)} {
		if _, e := normalizeNotificationDestination(notificationDestination{"ntfy", u, ""}); e == nil {
			t.Errorf("accepted topic %q", u)
		}
	}
}

func TestNotificationTransportWireAndPolicy(t *testing.T) {
	var calls atomic.Int32
	var status atomic.Int32
	status.Store(200)
	type captured struct{ path, auth, key, content, title, priority, body string }
	received := make(chan captured, 16)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, e := io.ReadAll(io.LimitReader(r.Body, notificationByteLimit+1))
		if e != nil {
			t.Error(e)
		}
		if r.Method != "POST" || r.URL.RawQuery != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			t.Error("unexpected request")
		}
		received <- captured{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Gotify-Key"), r.Header.Get("Content-Type"), r.Header.Get("Title"), r.Header.Get("Priority"), string(b)}
		code := int(status.Load())
		if code == 302 {
			w.Header().Set("Location", "https://elsewhere.example/collect")
		}
		if code == 429 {
			w.Header().Set("Retry-After", "99999")
		}
		if code == 202 {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "short")
			return
		}
		if code == 203 {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}

		if code == 201 {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, strings.Repeat("x", notificationByteLimit+1))
			return
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, "synthetic receiver response")
	}))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	var host string
	for _, name := range srv.Certificate().DNSNames {
		if validDNSHost(name) && !strings.Contains(name, "*") {
			host = name
			break
		}
	}
	if host == "" {
		t.Fatal("fixture certificate lacks DNS name")
	}
	ip := netip.MustParseAddr("1.1.1.1")
	resolve := func(_ context.Context, _, name string) ([]netip.Addr, error) {
		if name != host+"." {
			t.Error("not absolute DNS lookup")
		}
		return []netip.Addr{ip}, nil
	}
	var dials atomic.Int32
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		a, e := net.ResolveTCPAddr("tcp", address)
		if e != nil {
			return nil, e
		}
		if a.AddrPort().Addr().Unmap() != ip || a.Port != 443 {
			t.Error("unexpected pinned address")
		}
		conn, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if e != nil {
			return nil, e
		}
		return notificationFixtureConn{conn, a}, nil
	}
	event := notificationEvent{ID: strings.Repeat("a", 32), Category: "identity", Transition: "opening", Severity: "critical", Count: 4, OccurredAt: time.Now(), PodcastTitle: "Synthetic\n\u202e title"}
	var admits atomic.Int32
	admit := func(context.Context, notificationDestination) (trustedNetworkPolicy, error) {
		admits.Add(1)
		return trustedNetworkPolicy{}, nil
	}
	send := func(d notificationDestination) notificationResult {
		return deliverNotificationWith(t.Context(), d, event, admit, resolve, dial, pool)
	}
	var dest notificationDestination
	for _, provider := range []string{"gotify", "ntfy", "webhook"} {
		p := "/topic"
		if provider == "gotify" {
			p = "/message"
		}
		dest = notificationDestination{provider, "https://" + host + p, "synthetic-key"}
		if got := send(dest); got.Status != "accepted" {
			t.Fatalf("%s: %v", provider, got)
		}
		r := <-received
		if r.path != p || !strings.Contains(r.body, "Synthetic title: The publisher changed how episodes are identified") || strings.Contains(r.body, "synthetic-key") || strings.Contains(r.body, "\\u202e") {
			t.Fatal("unexpected text or disclosure")
		}
		switch provider {
		case "gotify":
			var v struct {
				Title, Message string
				Priority       int
			}
			if json.Unmarshal([]byte(r.body), &v) != nil || v.Priority != 8 || v.Title != "PodCairn: A feed no longer matches the archive" || r.key != dest.Token || r.auth != "" || r.content != "application/json" {
				t.Fatal("gotify protocol")
			}
		case "ntfy":
			if r.auth != "Bearer "+dest.Token || r.key != "" || r.priority != "5" || r.title != "PodCairn: A feed no longer matches the archive" || r.content != "text/plain; charset=utf-8" {
				t.Fatal("ntfy protocol")
			}
		case "webhook":
			var v notificationPayload
			if json.Unmarshal([]byte(r.body), &v) != nil || v.Version != 2 || v.ID != event.ID || v.Kind != "feed-mismatch" || v.Stage != "new" || v.Urgency != "high" || v.Count != 4 || v.Podcast != "Synthetic title" || r.auth != "Bearer "+dest.Token {
				t.Fatal("webhook protocol")
			}
		}
	}
	for _, tc := range []struct {
		code int
		want string
	}{{302, "redirect-rejected"}, {401, "authentication-rejected"}, {429, "rate-limited"}, {503, "receiver-failed"}, {201, "response-incomplete"}, {202, "response-incomplete"}, {400, "request-rejected"}, {404, "request-rejected"}, {413, "request-rejected"}, {422, "request-rejected"}, {405, "request-rejected"}, {409, "request-rejected"}, {410, "request-rejected"}, {415, "request-rejected"}, {408, "receiver-failed"}, {425, "receiver-failed"}} {
		status.Store(int32(tc.code))
		got := send(dest)
		<-received
		if got.Status != tc.want || got.Message != slices.Contains([]int{400, 409, 413, 415, 422}, tc.code) || tc.code == 429 && got.RetryAfter != time.Hour {
			t.Fatal(tc, got)
		}
	}
	status.Store(203)
	timed, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	got := deliverNotificationWith(timed, dest, event, admit, resolve, dial, pool)
	cancel()
	select {
	case <-received:
	default:
		t.Fatal("deadline expired before receiver admission", got)
	}
	if got.Status != "timeout" {
		t.Fatal("stalled response", got)
	}
	cancelled, stop := context.WithCancel(t.Context())
	done := make(chan notificationResult, 1)
	go func() { done <- deliverNotificationWith(cancelled, dest, event, admit, resolve, dial, pool) }()
	select {
	case <-received:
	case got := <-done:
		stop()
		t.Fatal("delivery finished before cancellation", got)
	case <-time.After(notificationTimeout):
		stop()
		<-done
		t.Fatal("receiver admission did not complete")
	}
	stop()
	if got := <-done; got.Status != "cancelled" {
		t.Fatal("cancelled response", got)
	}
	status.Store(200)

	before := calls.Load()
	beforeDials := dials.Load()
	mixed := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{ip, netip.MustParseAddr("127.0.0.1")}, nil
	}
	if got := deliverNotificationWith(t.Context(), dest, event, admit, mixed, dial, pool); got.Status != "destination-denied" || dials.Load() != beforeDials {
		t.Fatal("mixed DNS accepted", got)
	}
	for _, revokeAt := range []int32{2, 3} {
		var n atomic.Int32
		revoke := func(context.Context, notificationDestination) (trustedNetworkPolicy, error) {
			if n.Add(1) >= revokeAt {
				return trustedNetworkPolicy{}, errOutboundPolicy
			}
			return trustedNetworkPolicy{}, nil
		}
		if got := deliverNotificationWith(t.Context(), dest, event, revoke, resolve, dial, pool); got.Status != "destination-denied" {
			t.Fatal("revoked destination", got)
		}
	}
	if got := deliverNotificationWith(t.Context(), dest, event, admit, resolve, dial, x509.NewCertPool()); got.Status != "tls-rejected" {
		t.Fatal("bad TLS", got)
	}
	// Exercise saved private-address authorization through the real catalogue,
	// keeping the receiver and its TLS certificate wholly synthetic.
	ctx := t.Context()
	archive, _, _ := syntheticArchive(t)
	c := archive.catalogue
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: dest.Provider, Endpoint: dest.Endpoint, Token: dest.Token, CredentialAction: "replace", Enabled: true}))
	settings, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	privateAdmission := notificationAdmissionFor(c, settings.Revision, false)
	ip = netip.MustParseAddr("10.23.45.67")
	status.Store(200)
	beforePrivate := dials.Load()
	if got := deliverNotificationWith(ctx, dest, event, privateAdmission, resolve, dial, pool); got.Status != "destination-denied" || dials.Load() != beforePrivate {
		t.Fatal("private destination without rule", got)
	}
	policy, e := loadTrustedNetworkPolicy(ctx, c)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, c, policy.revision(), "add", trustedNetworkRule{CIDR: ip.String() + "/32", Host: host, Ports: "443", Enabled: true}))
	if got := deliverNotificationWith(ctx, dest, event, privateAdmission, resolve, dial, pool); got.Status != "accepted" {
		t.Fatal("authorized private destination", got)
	}
	<-received
	policy, e = loadTrustedNetworkPolicy(ctx, c)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, c, policy.revision(), "remove", policy.Rules[0]))
	beforePrivate = dials.Load()
	if got := deliverNotificationWith(ctx, dest, event, privateAdmission, resolve, dial, pool); got.Status != "destination-denied" || dials.Load() != beforePrivate {
		t.Fatal("revoked private destination", got)
	}
	ip = netip.MustParseAddr("1.1.1.1")
	before = calls.Load()

	event.Category = "untrusted\nheader"
	if got := send(dest); got.Status != "invalid-event" || calls.Load() != before {
		t.Fatal("invalid event or extra request", got, calls.Load(), before)
	}
	if admits.Load() < 3 {
		t.Fatal("no admission recheck")
	}
}

// A rule for another port admits the receiver, and without one nothing is asked.
func TestNotificationToAnotherPort(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	const endpoint = "https://notify.example.org:8443/x"
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: endpoint, CredentialAction: "clear", Enabled: true}))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	for _, rule := range []bool{false, true} {
		if rule {
			p, e := loadTrustedNetworkPolicy(ctx, c)
			catMust(t, e)
			catMust(t, changeTrustedNetworkRule(ctx, c, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1/32", Host: "notify.example.org", Ports: "8443", Enabled: true}))
		}
		lookups, dials := 0, 0
		got := deliverNotificationWith(ctx, notificationDestination{Provider: "webhook", Endpoint: endpoint}, notificationEvent{ID: strings.Repeat("a", 32), Category: "test", Transition: "test", Severity: "info", OccurredAt: time.Now()}, notificationAdmissionFor(c, s.Revision, false), func(context.Context, string, string) ([]netip.Addr, error) {
			lookups++
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}, func(context.Context, string, string) (net.Conn, error) {
			dials++
			return nil, errors.New("synthetic")
		}, nil)
		want, status := 0, "destination-denied"
		if rule {
			want, status = 1, "connection-failed"
		}
		if got.Status != status || lookups != want || dials != want {
			t.Fatal("rule", rule, got.Status, lookups, dials)
		}
	}
}

// What a receiver refuses is known before the text that follows, however long
// or incomplete that is.
func TestReceiverRefusalWithAnyBody(t *testing.T) {
	kind := ""
	code := 429
	location := ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Retry-After", "1800")
		if location != "" {
			w.Header().Set("Location", location)
		}
		if kind == "breaks off" {
			w.Header().Set("Content-Length", "100")
		}
		w.WriteHeader(code)
		switch kind {
		case "long":
			_, _ = io.WriteString(w, strings.Repeat("x", notificationByteLimit+1))
		case "never ends":
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, "short")
		}
	}))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	var host string
	for _, name := range srv.Certificate().DNSNames {
		if validDNSHost(name) && !strings.Contains(name, "*") {
			host = name
			break
		}
	}
	if host == "" {
		t.Fatal("fixture certificate lacks DNS name")
	}
	ip := netip.MustParseAddr("1.1.1.1")
	resolve := func(_ context.Context, _, name string) ([]netip.Addr, error) {
		if name != host+"." {
			t.Error("not absolute DNS lookup")
		}
		return []netip.Addr{ip}, nil
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		a, e := net.ResolveTCPAddr("tcp", address)
		if e != nil {
			return nil, e
		}
		if a.AddrPort().Addr().Unmap() != ip || a.Port != 443 {
			t.Error("unexpected pinned address")
		}
		conn, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if e != nil {
			return nil, e
		}
		return notificationFixtureConn{conn, a}, nil
	}
	event := notificationEvent{ID: strings.Repeat("a", 32), Category: "identity", Transition: "opening", Severity: "critical", Count: 4, OccurredAt: time.Now(), PodcastTitle: "Synthetic\n\u202e title"}
	admit := func(context.Context, notificationDestination) (trustedNetworkPolicy, error) {
		return trustedNetworkPolicy{}, nil
	}
	send := func(d notificationDestination) notificationResult {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		return deliverNotificationWith(ctx, d, event, admit, resolve, dial, pool)
	}
	dest := notificationDestination{"webhook", "https://" + host + "/topic", ""}
	for _, code = range []int{429, 401} {
		for _, kind = range []string{"short", "long", "breaks off", "never ends"} {
			got := send(dest)
			t.Log(code, kind, got.Status, got.RetryAfter)
			if !got.receiverWide() {
				t.Error(code, "with a body that is", kind, "is no refusal:", got.Status)
			}
		}
	}
	// The same holds for a redirect, wherever it leads.
	kind = "short"
	for _, code = range []int{301, 302, 303, 307, 308} {
		for _, location = range []string{"https://" + host + "/other", "https://%zz/", "://"} {
			if got := send(dest); got.Status != "redirect-rejected" {
				t.Errorf("%d to %q: %s", code, location, got.Status)
			}
		}
	}
}
