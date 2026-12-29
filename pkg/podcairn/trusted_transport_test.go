package podcairn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrustedNetworkLocatorSyntax(t *testing.T) {
	for _, raw := range []string{"https://media.example/feed", "https://media.example:443/feed", "https://media.example:8443/feed", "https://media.example:65535/feed"} {
		if !validNewLocator(raw) {
			t.Fatal("structurally valid acquisition locator refused")
		}
	}
	for _, raw := range []string{"http://media.example:8443/feed", "https://media.example:0/feed", "https://media.example:65536/feed", "https://media.example:0443/feed", "https://media.example:/feed", "https://10.0.0.1:8443/feed", "https://[fd00::1]:8443/feed", "https://user@media.example:8443/feed", "https://media.example:8443/feed#fragment"} {
		if validNewLocator(raw) {
			t.Fatal("invalid acquisition locator admitted", raw)
		}
	}
	if validPublicLocator("https://media.example:8443/feed") || companionURL("https://media.example:8443/show/feed", "audio.mp3") != "https://media.example:8443/show/audio.mp3" {
		t.Fatal("public and acquisition locator scopes confused")
	}
}

func TestTrustedNetworkCheckedDial(t *testing.T) {
	p := trustedNetworkPolicy{Rules: []trustedNetworkRule{
		{CIDR: "10.0.0.1/32", Host: "media.example", Ports: "443,8443", Enabled: true},
		{CIDR: "fd00::1/128", Host: "media.example", Ports: "443,8443", Enabled: true},
		{CIDR: "100.64.0.0/24", Ports: "443", Enabled: true},
	}}
	for _, tc := range []struct {
		name, target, answers, peer string
		allow, review, loadError    bool
		loads, dials                int
	}{
		{"public", "media.example:443", "8.8.8.8", "", true, false, false, 0, 1},
		{"private", "media.example:8443", "10.0.0.1 fd00::1", "", true, false, false, 2, 1},
		{"mixed allowed", "media.example:443", "8.8.8.8 10.0.0.1 fd00::1", "", true, false, false, 1, 1},
		{"mixed denied", "media.example:443", "8.8.8.8 10.0.0.2", "", false, false, false, 1, 0},
		{"mixed public nonstandard", "media.example:8443", "10.0.0.1 8.8.8.8", "", false, false, false, 2, 0},
		{"v6", "media.example:8443", "fd00::1", "", true, false, false, 2, 1},
		{"cgnat", "other.example:443", "100.64.0.10", "", true, false, false, 1, 1},
		{"wrong name", "other.example:443", "10.0.0.1", "", false, false, false, 1, 0},
		{"wrong port", "media.example:444", "10.0.0.1", "", false, false, false, 1, 0},
		{"wrong host", "other.example:8443", "10.0.0.1", "", false, false, false, 1, 0},
		{"review, other port", "media.example:8443", "10.0.0.1", "", false, true, false, 1, 0},
		{"metadata", "media.example:443", "10.0.0.1 169.254.169.254", "", false, false, false, 1, 0},
		{"loopback", "media.example:443", "10.0.0.1 ::ffff:127.0.0.1", "", false, false, false, 1, 0},
		{"multicast", "media.example:443", "10.0.0.1 ff02::1", "", false, false, false, 1, 0},
		{"zone", "media.example:443", "fd00::1%test", "", false, false, false, 1, 0},
		{"mapped zone", "media.example:443", "::ffff:10.0.0.1%test", "", false, false, false, 1, 0},
		{"mapped", "media.example:443", "::ffff:10.0.0.1", "", true, false, false, 1, 1},
		{"review", "media.example:443", "10.0.0.1", "", false, true, false, 1, 0},
		{"loader failure", "media.example:443", "10.0.0.1", "", false, false, true, 1, 0},
		{"loader failure, other port", "media.example:8443", "10.0.0.1", "", false, false, true, 1, 0},
		{"wrong peer", "media.example:8443", "10.0.0.1", "10.0.0.2:8443", false, false, false, 2, 1},
		{"wrong peer port", "media.example:8443", "10.0.0.1", "10.0.0.1:443", false, false, false, 2, 1},
		{"wrong peer zone", "media.example:8443", "fd00::1", "[fd00::1%test]:8443", false, false, false, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups, loads, dials := 0, 0, 0
			var ips []netip.Addr
			for _, raw := range strings.Fields(tc.answers) {
				ips = append(ips, netip.MustParseAddr(raw))
			}
			host, port, _ := net.SplitHostPort(tc.target)
			d := checkedPolicyDial(func(_ context.Context, network, name string) ([]netip.Addr, error) {
				lookups++
				if network != "ip" || name != host+"." {
					t.Fatal("resolver scope changed")
				}
				return ips, nil
			}, func(_ context.Context, network, address string) (net.Conn, error) {
				dials++
				if address != net.JoinHostPort(ips[0].Unmap().String(), port) {
					t.Fatal("dial not pinned to checked answer")
				}
				peer := address
				if tc.peer != "" {
					peer = tc.peer
				}
				a := netip.MustParseAddrPort(peer)
				c, other := net.Pipe()
				other.Close()
				return fixturePeer{c, net.TCPAddrFromAddrPort(a)}, nil
			}, func(context.Context) (trustedNetworkPolicy, error) {
				loads++
				q := p
				q.ReviewRequired = tc.review
				if tc.loadError {
					return q, errors.New("synthetic-private-diagnostic")
				}
				return q, nil
			})
			c, e := d(t.Context(), "tcp", tc.target)
			if c != nil {
				c.Close()
			}
			refusal := errOutboundPolicy
			if tc.loadError {
				refusal = errOutboundFetch // not known, so not denied
			}
			asked := 1
			if port != "443" && tc.loads == 1 {
				asked = 0 // this port always needs a rule, and none is about it
			}
			if tc.allow && e != nil || !tc.allow && !errors.Is(e, refusal) || lookups != asked || loads != tc.loads || dials != tc.dials {
				t.Fatalf("admission mismatch: %v, lookup/load/dial %d/%d/%d", e, lookups, loads, dials)
			}
		})
	}
}

// A fresh synthetic CA and wildcard leaf exercise the real TLS verifier,
// including chain and hostname validation. Only the DNS answer and TCP peer
// are simulated; the HTTPS connection and certificate checks are real.
func trustedNetworkTLS(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	catMust(t, e)
	leafKey, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	catMust(t, e)
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Synthetic CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, e := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	catMust(t, e)
	ca, e = x509.ParseCertificate(caDER)
	catMust(t, e)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"*.example"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, e := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	catMust(t, e)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}, roots
}

func TestTrustedNetworkHTTPSRevocation(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	policy, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, policy.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Ports: "8443", Enabled: true}))
	setEnabled := func(enabled bool) error {
		p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
		if e != nil {
			return e
		}
		rule := p.Rules[0]
		rule.Enabled = enabled
		return changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "edit", rule)
	}
	var requests, dials, loads, lookups atomic.Int32
	var changed atomic.Bool
	cert, roots := trustedNetworkTLS(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.TLS.ServerName != "media.example" || req.Host != "media.example:8443" || req.ProtoMajor != 1 || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("Referer") != "" {
			t.Error("logical TLS/HTTP authority or header boundary changed")
		}
		switch req.URL.Path {
		case "/revoke", "/finish":
			if e := setEnabled(false); e != nil {
				t.Error("could not revoke synthetic rule", e)
				w.WriteHeader(500)
				return
			}
			if req.URL.Path == "/revoke" {
				http.Redirect(w, req, "/feed", http.StatusFound)
				return
			}
		case "/redirect":
			http.Redirect(w, req, "/feed", http.StatusFound)
			return
		}
		io.WriteString(w, `<rss><channel><title>Recording</title><item><guid>episode-one</guid><enclosure url="audio.mp3"/></item></channel></rss>`)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := newCatalogueCheckedClient(ctx, r.catalogue)
	tr := client.http.Transport.(*http.Transport)
	defer tr.CloseIdleConnections()
	if !tr.DisableKeepAlives || tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.Proxy != nil || tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("policy-aware transport permits stale or unsafe connections")
	}
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedPolicyDial(func(_ context.Context, _, name string) ([]netip.Addr, error) {
		lookups.Add(1)
		if name != "media.example." && name != "deep.media.example." {
			t.Error("unexpected DNS scope")
		}
		if changed.Load() {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}, func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		if address != "10.0.0.1:8443" {
			t.Error("unchecked peer selected")
		}
		c, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if e != nil {
			return nil, e
		}
		return fixturePeer{c, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8443}}, nil
	}, func(ctx context.Context) (trustedNetworkPolicy, error) {
		loads.Add(1)
		return loadTrustedNetworkPolicy(ctx, r.catalogue)
	})
	const base = "https://media.example:8443"
	// scopedClient is used by scheduler jobs; it must retain the live policy.
	scoped := scopedClient(ctx, client, nil)
	fetch := func(path string, success bool) {
		t.Helper()
		f, effective, _, e := fetchCatalogueSnapshot(scoped, base+path)
		defer f.releaseCapacity()
		if success {
			catMust(t, e)
			if f.Channel.Items[0].Enclosure.URL != base+"/audio.mp3" || !strings.HasPrefix(effective, base) {
				t.Fatal("explicit-port resource scope lost")
			}
		} else if !errors.Is(e, errOutboundPolicy) || e.Error() != errOutboundPolicy.Error() {
			t.Fatal("policy refusal was lost or disclosed context", e)
		}
	}
	fetch("/redirect", true)
	// The rules for this port are read before and after each lookup.
	if dials.Load() != 2 || loads.Load() != 4 || requests.Load() != 2 {
		t.Fatal("redirect did not receive independent admission")
	}
	fetch("/finish", true) // admitted bounded response may finish
	fetch("/feed?token=synthetic-secret", false)
	if dials.Load() != 3 || requests.Load() != 3 {
		t.Fatal("revoked rule allowed a later request")
	}
	catMust(t, setEnabled(true))
	fetch("/revoke", false) // revoked while returning the redirect
	if dials.Load() != 4 || requests.Load() != 4 {
		t.Fatal("revoked rule allowed redirect hop")
	}
	catMust(t, setEnabled(true))
	changed.Store(true)
	fetch("/feed", false)
	if dials.Load() != 4 || requests.Load() != 4 {
		t.Fatal("mixed changed DNS answers admitted")
	}
	changed.Store(false)
	fetch("/feed", true)
	if dials.Load() != 5 || requests.Load() != 5 || loads.Load() != 2*lookups.Load()+2 {
		t.Fatal("correction did not recover or reused connection")
	}
	// A trusted address is not certificate authority. Use a fresh transport
	// with an empty trust store and a separately authorized mismatched host.
	bad := newPolicyCheckedClient(ctx, nil)
	bt := bad.http.Transport.(*http.Transport)
	bt.TLSClientConfig.RootCAs = x509.NewCertPool()
	bt.DialContext = tr.DialContext
	// The fixed public URL policy rejects this explicit port even with the
	// synthetic private dialer. A real policy-aware request must reach TLS.
	if _, e := bad.Get(base + "/feed"); !errors.Is(e, errOutboundPolicy) {
		t.Fatal("fixed public client admitted nonstandard port")
	}
	bad = newCatalogueCheckedClient(ctx, r.catalogue)
	bt = bad.http.Transport.(*http.Transport)
	bt.TLSClientConfig.RootCAs = x509.NewCertPool()
	bt.DialContext = tr.DialContext
	if _, e := bad.Get(base + "/feed"); !errors.Is(e, errOutboundFetch) || requests.Load() != 5 {
		t.Fatal("untrusted chain reached HTTP", e)
	}
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "deep.media.example", Ports: "8443", Enabled: true}))
	if _, e := client.Get("https://deep.media.example:8443/feed"); !errors.Is(e, errOutboundFetch) || requests.Load() != 5 {
		t.Fatal("invalid wildcard hostname reached HTTP", e)
	}
}

func TestTrustedNetworkRevokedDuringResolution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), patience(5*time.Second))
	defer cancel()
	r, _, _ := syntheticArchive(t)
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Enabled: true}))
	started, resolved := make(chan struct{}), make(chan struct{})
	var dialed atomic.Bool
	d := checkedPolicyDial(func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		close(started)
		select {
		case <-resolved:
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, func(context.Context, string, string) (net.Conn, error) {
		dialed.Store(true)
		return nil, io.EOF
	}, func(ctx context.Context) (trustedNetworkPolicy, error) {
		return loadTrustedNetworkPolicy(ctx, r.catalogue)
	})
	done := make(chan error, 1)
	go func() { _, e := d(ctx, "tcp", "media.example:443"); done <- e }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("resolver did not start")
	}
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "remove", p.Rules[0]))
	close(resolved)
	if e = <-done; !errors.Is(e, errOutboundPolicy) || dialed.Load() {
		t.Fatal("in-progress DNS retained revoked authority", e)
	}
}

func TestTrustedNetworkArchiveLifecycle(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	audio := readSemanticFixture(t, "media/plain.mp3")
	captions := readSemanticFixture(t, "rss-semantics/transcript.vtt")
	var imageBytes bytes.Buffer
	catMust(t, png.Encode(&imageBytes, image.NewGray(image.Rect(0, 0, 8, 8))))
	const base = "https://media.example:8443"
	const source = base + "/feed?token=synthetic-source-marker"
	const feed = `<rss xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:p="https://podcastindex.org/namespace/1.0"><channel><title>Recording</title><item><guid>episode-one</guid><title>Episode one</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="audio.mp3" type="audio/mpeg"/><i:image href="image.png"/><p:transcript url="captions.vtt" type="text/vtt"/></item></channel></rss>`
	cert, roots := trustedNetworkTLS(t)
	var requests atomic.Int32
	var migrate atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		typ := "application/rss+xml"
		body := []byte(feed)
		switch req.URL.Path {
		case "/feed":
			if migrate.Load() {
				body = bytes.ReplaceAll(body, []byte("episode-one"), []byte("synthetic-new-identity"))
			}
		case "/audio.mp3":
			typ, body = "audio/mpeg", audio
		case "/image.png":
			typ, body = "image/png", imageBytes.Bytes()
		case "/captions.vtt":
			typ, body = "text/vtt", captions
		default:
			t.Error("unexpected acquisition path")
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", typ)
		w.Write(body)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	client := newCatalogueCheckedClient(ctx, r.catalogue)
	tr := client.http.Transport.(*http.Transport)
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedPolicyDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}, func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "10.0.0.1:8443" {
			t.Error("unexpected checked peer")
		}
		c, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if e != nil {
			return nil, e
		}
		return fixturePeer{c, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8443}}, nil
	}, func(ctx context.Context) (trustedNetworkPolicy, error) {
		return loadTrustedNetworkPolicy(ctx, r.catalogue)
	})
	if _, e := createCatalogueSubscription(ctx, r, client, source); !errors.Is(e, errOutboundPolicy) || requests.Load() != 0 {
		t.Fatal("default policy admitted private subscription", e)
	}
	catalogueCount(t, r.catalogue, "podcasts", 0)
	setRule := func(enabled bool) {
		t.Helper()
		p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
		catMust(t, e)
		if len(p.Rules) == 0 {
			catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Ports: "8443", Enabled: enabled}))
		} else {
			rule := p.Rules[0]
			rule.Enabled = enabled
			catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "edit", rule))
		}
	}
	setRule(true)
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	setRule(false)
	if e := ingestCatalogueEpisode(ctx, r, client, j); !errors.Is(e, errOutboundPolicy) || requests.Load() != 1 {
		t.Fatal("revoked rule admitted episode", e)
	}
	catalogueCount(t, r.catalogue, "intents", 0)
	setRule(true)
	next, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if next.id != j.id {
		t.Fatal("policy failure reallocated episode")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, next))
	for i := 0; i < 5; i++ {
		done, e := acquireCompanion(ctx, r, client, id, newPassBudget())
		catMust(t, e)
		if done {
			break
		}
		if i == 4 {
			t.Fatal("companion queue did not converge")
		}
	}
	before, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	original := filepath.Join(media, before.folder, before.name)
	assertUpgradeBytes(t, original, audio)
	// A valid proposal obtained before a trust revocation is not authority
	// to fetch or confirm the now-disallowed representation.
	migrate.Store(true)
	var preview bytes.Buffer
	catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-preview"}, &preview))
	var proposed struct {
		Token    string `json:"confirmation_token"`
		Proposed int
	}
	catMust(t, json.Unmarshal(preview.Bytes(), &proposed))
	if proposed.Token == "" || proposed.Proposed != 1 {
		t.Fatal("expected one corroborated prospective mapping")
	}
	setRule(false)
	count := requests.Load()
	metaBefore, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if e = runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-confirm", Token: proposed.Token, Confirm: true}, &bytes.Buffer{}); !errors.Is(e, errOutboundPolicy) || requests.Load() != count {
		t.Fatal("revoked rule admitted confirmation", e)
	}
	metaAfter, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if metaBefore.Generation != metaAfter.Generation || metaBefore.SourceGeneration != metaAfter.SourceGeneration || metaBefore.FeedURL != metaAfter.FeedURL {
		t.Fatal("refused confirmation changed accepted authority")
	}
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
	assertUpgradeBytes(t, original, audio)
	migrate.Store(false)
	if e := refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errOutboundPolicy) || requests.Load() != count {
		t.Fatal("revoked rule admitted refresh", e)
	}
	// Local delivery has no dependence on current upstream permission.
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	status, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	if status != 200 || bytes.Contains(body, []byte("media.example")) || bytes.Contains(body, []byte("synthetic-source-marker")) || !bytes.Contains(body, []byte("<itunes:image")) || !bytes.Contains(body, []byte("<podcast:transcript")) {
		t.Fatal("revocation affected local feed or exposed private source", status)
	}
	doc := g.feed(t, id, cred, 1)
	u, e := url.Parse(doc.Channel.Items[0].Enclosure.URL)
	catMust(t, e)
	status, _, body = g.exchange(t, "GET", u.RequestURI(), cred, nil, nil)
	if status != 200 || !bytes.Equal(body, audio) || requests.Load() != count {
		t.Fatal("local media depended on upstream trust", status)
	}
	catMust(t, os.Remove(original)) // only the isolated synthetic test archive
	_, e = previewRepair(ctx, r, id, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
	if !errors.Is(e, errOutboundPolicy) || requests.Load() != count {
		t.Fatal("revoked rule admitted upstream repair", e)
	}
	setRule(true)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	p, e := previewRepair(ctx, r, id, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, id, j.id, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	assertUpgradeBytes(t, original, audio)
	after, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if before.hash != after.hash || before.folder != after.folder || before.name != after.name {
		t.Fatal("repair changed original identity")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
