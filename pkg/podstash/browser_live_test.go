//go:build browser

package podstash

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise browser-generated forms and cookies through real TLS termination
// and the production proxy/auth middleware. Only synthetic local fixtures.
func TestRealBrowserForms(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	var posts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.Header.Get("Origin") != g.origin {
				t.Error("browser did not send configured origin")
			}
			posts.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	defer backend.Close()
	target, e := url.Parse(backend.URL)
	catMust(t, e)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = r.In.Host
		r.Out.Header.Set("X-Forwarded-Proto", "https")
		r.Out.Header.Set("X-Forwarded-For", "192.0.2.1")
	}}
	front := httptest.NewUnstartedServer(proxy)
	g.host = front.Listener.Addr().String()
	g.origin = "https://" + g.host
	front.StartTLS()
	defer front.Close()
	scratch := t.TempDir()
	opml := filepath.Join(scratch, "synthetic.opml")
	catMust(t, os.WriteFile(opml, []byte(`<opml><body><outline xmlUrl="https://import.invalid/feed"/></body></opml>`), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	cmd := exec.CommandContext(ctx, "node", "../../tools/test-browser-forms.mjs", browser, front.URL, scratch, opml)
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if posts.Load() != 3 || len(app.scheduler.queue) != 2 {
		t.Fatalf("unexpected browser posts=%d queue=%d", posts.Load(), len(app.scheduler.queue))
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
}
