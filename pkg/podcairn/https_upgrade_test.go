package podcairn

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

// Plain http:// publisher locators are requested over HTTPS on the default
// port only; the declared locator stays the identity and nothing is sent in
// cleartext.
func TestPlainHTTPLocatorUpgrade(t *testing.T) {
	for raw, want := range map[string]string{
		"http://example.com/a.ogg?x=1":     "https://example.com/a.ogg?x=1",
		"http://example.com:80/a.ogg":      "https://example.com/a.ogg",
		"http://example.com//double/a.ogg": "https://example.com//double/a.ogg",
		"http://example.com:8080/a.ogg":    "http://example.com:8080/a.ogg",
		"https://example.com/a.ogg":        "https://example.com/a.ogg",
		"ftp://example.com/a.ogg":          "ftp://example.com/a.ogg",
	} {
		u, _ := url.Parse(raw)
		if got := httpsLocator(u).String(); got != want {
			t.Fatalf("%s upgraded to %s", raw, got)
		}
		if u.String() != raw {
			t.Fatalf("declared locator %s modified", raw)
		}
	}
	for raw, ok := range map[string]bool{
		"http://example.com/feed.xml":      true,
		"http://example.com:80/feed.xml":   true,
		"http://example.com:8080/feed.xml": false,
		"http://127.0.0.1/feed.xml":        false,
		"http://user:pw@example.com/f":     false,
		"ftp://example.com/feed.xml":       false,
	} {
		if validNewLocator(raw) != ok || validPublicLocator(raw) != ok {
			t.Fatalf("locator %s acceptance = %v", raw, !ok)
		}
	}
	if companionURL("http://example.com/feed.xml", "cover.jpg") != "http://example.com/cover.jpg" || companionURL("https://example.com/feed.xml", "http://example.com:8080/c.jpg") != "" {
		t.Fatal("companion locator upgrade")
	}

	var plain int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			plain++
		}
		switch r.URL.Path {
		case "/down":
			http.Redirect(w, r, "http://example.com/final", 302)
		default:
			io.WriteString(w, "<rss><channel/></rss>")
		}
	}))
	defer srv.Close()
	client := newCheckedClient(t.Context())
	tr := client.http.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedDial(func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			t.Errorf("dial %s", addr)
		}
		d := net.Dialer{}
		c, err := d.DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return fixturePeer{c, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}}, nil
	})
	resp, err := fetchURL(client, "http://example.com/episode.ogg", time.Minute)
	if err != nil {
		t.Fatalf("upgraded fetch: %v", err)
	}
	resp.Body.Close()
	if resp.Request.URL.Scheme != "https" || plain != 0 {
		t.Fatal("plain HTTP request sent")
	}
	for _, raw := range []string{"http://example.com/down", "http://example.com:8080/episode.ogg"} {
		if resp, err := fetchURL(client, raw, time.Minute); err == nil {
			resp.Body.Close()
			t.Fatalf("%s accepted", raw)
		}
	}
}
