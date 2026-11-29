//go:build browser

package podcairn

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
	"syscall"
	"testing"
	"time"
)

// Exercise browser-generated forms and cookies through real TLS termination
// and the production proxy/auth middleware. Only synthetic local fixtures.
func TestRealBrowserForms(t *testing.T) {
	roots, _, episode, _, _, _, _ := upstreamRepairFixture(t)
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	app := &App{Roots: roots, DataDir: anchorDir(roots.media), Client: newCheckedClient(appCtx), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), DownloadWorkers: 2, coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(appCtx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	var posts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n := posts.Add(1)
			if n <= 5 && r.Header.Get("Origin") != g.origin || n == 6 && r.Header.Get("Origin") != "null" {
				t.Error("browser generated unexpected origin")
			}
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
	ctx, cancel := context.WithTimeout(context.Background(), 95*time.Second)
	defer cancel()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	cmd := exec.CommandContext(ctx, "node", "../../tools/test-browser-forms.mjs", browser, front.URL, scratch, opml, "/podcasts/"+publicID(testPodcastID), episode)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if posts.Load() != 6 || len(app.scheduler.queue) != 2 {
		t.Fatalf("unexpected browser posts=%d queue=%d", posts.Load(), len(app.scheduler.queue))
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
}
