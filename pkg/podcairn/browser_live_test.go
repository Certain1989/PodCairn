//go:build browser

package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"image/color"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func browserCaptureDir(t *testing.T) string {
	t.Helper()
	root := os.Getenv("PODCAIRN_BROWSER_CAPTURE_DIR")
	if root == "" {
		return t.TempDir()
	}
	dir := filepath.Join(root, strings.ReplaceAll(t.Name(), "/", "_"))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PODCAIRN_PRIVATE_SCREENSHOTS", dir)
	return dir
}

// Exercise browser-generated forms and cookies through real TLS termination
// and the production proxy/auth middleware. Only synthetic local fixtures.
func TestRealBrowserForms(t *testing.T) {
	roots, _, episode, _, _, _, _ := upstreamRepairFixture(t)
	appCtx, appCancel := context.WithCancel(t.Context())
	defer appCancel()
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	client := nativeTestClient(t, appCtx, &count, &reject)
	deletionID, e := createCatalogueSubscription(appCtx, roots, client, "https://media.invalid/feed")
	catMust(t, e)
	job, e := nextCatalogueJob(appCtx, roots.catalogue, deletionID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(appCtx, roots, client, job))
	_, e = acquireCatalogueCover(appCtx, roots, client, deletionID, newPassBudget())
	catMust(t, e)
	deletionFolder, e := catalogueFolder(appCtx, roots.catalogue, deletionID)
	catMust(t, e)
	deletionPath := "/podcasts/" + publicID(deletionID)
	// Separate pending history for the pagination regression; neither the
	// one-episode repair fixture nor the deletion authorization is changed.
	paginationID := browserPaginationArchive(t, appCtx, roots)
	paginationPath := "/podcasts/" + publicID(paginationID)
	app := &App{Roots: roots, DataDir: anchorDir(roots.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(appCtx, app)
	g := testGate(t, app)
	routes := app.routes()
	var deletionJob atomic.Pointer[string]
	var deletionPolls atomic.Int32
	var contendedCover atomic.Bool
	var wholeVerifications atomic.Int32
	// The wrapper is inside the auth gate so it sees the validated form.
	// Run only the explicit synthetic verifications, without contacting
	// the upstream locators used by the native fallback admission tests.
	h := g.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The initial home document loads multiple covers in parallel. Make
		// one actual authenticated cover read encounter catalogue contention.
		if r.Method == http.MethodGet && r.URL.Path == "/podcasts/"+publicID(testPodcastID)+"/cover.jpg" && contendedCover.CompareAndSwap(false, true) {
			roots.catalogue.mu.Lock()
			defer roots.catalogue.mu.Unlock()
			routes.ServeHTTP(w, r)
			return
		}
		// Hold the actual catalogue mutex for the first status read after
		// durable authorization. Let the next GET report progress, then run
		// the real deletion pass. No simulated status or fake response.
		if id := deletionJob.Load(); id != nil && r.Method == http.MethodGet && r.URL.Path == "/jobs/"+*id && inlineAction(r) {
			switch deletionPolls.Add(1) {
			case 1:
				roots.catalogue.mu.Lock()
				routes.ServeHTTP(w, r)
				roots.catalogue.mu.Unlock()
				return
			case 2:
				routes.ServeHTTP(w, r)
				app.scheduler.deletionPass()
				return
			}
		}
		routes.ServeHTTP(w, r)
		// The first verification of the whole podcast stays queued: the
		// browser cancels it. Later ones run.
		wholeVerify := r.URL.Path == "/podcasts/"+publicID(testPodcastID)+"/verify" && r.PostForm.Get("episode") == "" && wholeVerifications.Add(1) > 1
		runVerify := strings.HasSuffix(r.URL.Path, "/verify") && (r.PostForm.Get("episode") == episode || wholeVerify)
		runLifecycle := r.URL.Path == deletionPath+"/refresh" || r.URL.Path == deletionPath+"/delete"
		if r.Method == http.MethodPost && r.Header.Get("Accept") == "application/json" && (runVerify || runLifecycle) {
			// Only advance the explicitly exercised job. The fixture has no
			// live coordinator: unrelated subscription admissions must stay
			// queued, not be drained and marked failed by this test seam.
			matches := func(job schedulerJob) bool {
				return runVerify && job.kind == "verify" && job.podcastID == testPodcastID && (job.episode == episode || wholeVerify && job.episode == "") || runLifecycle && job.podcastID == deletionID && job.kind == strings.TrimPrefix(r.URL.Path, deletionPath+"/")
			}
			app.scheduler.mu.Lock()
			found := false
			for i, job := range app.scheduler.queue {
				if matches(job) {
					copy(app.scheduler.queue[1:i+1], app.scheduler.queue[:i])
					app.scheduler.queue[0] = job
					found = true
					break
				}
			}
			app.scheduler.mu.Unlock()
			if found {
				job, ok := app.scheduler.pop()
				if !ok || !matches(job) {
					t.Error("synthetic browser job selection failed")
					return
				}
				if job.kind == "refresh" {
					count.Store(2)
				}
				if job.kind == "delete" {
					// Split the synthetic worker at a real journal boundary
					// to exercise monitoring beyond the first pass.
					if e := beginConfirmedDeletion(appCtx, roots, job.podcastID, job.generation, job.deleteOwned, job.deleteRetire); e != nil {
						t.Error("synthetic deletion admission failed", e)
						app.scheduler.finish(job, deletionRefusal(e))
					} else {
						app.scheduler.finish(job, deletionContinues)
						id := job.id
						deletionJob.Store(&id)
					}
				} else {
					app.scheduler.runJob(job)
				}
			}
		}
	}))
	var posts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n := posts.Add(1)
			if n != 6 && r.Header.Get("Origin") != g.origin || n == 6 && r.Header.Get("Origin") != "null" {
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
	}, ModifyResponse: func(resp *http.Response) error {
		// Downloads may not emit Network.responseReceived in the page
		// session. Observe the actual protected HTTP response as well.
		// Only fixed action classes and status codes, never private URLs,
		// credentials, response bodies or request fields.
		if resp.Request.Method == http.MethodPost {
			action := "management"
			if resp.Request.URL.Path == "/opml/export" {
				action = "export"
			}
			t.Logf("browser POST %s status=%d", action, resp.StatusCode)
		} else if resp.StatusCode >= 400 {
			t.Logf("browser read status=%d", resp.StatusCode)
		}
		return nil
	}}
	front := httptest.NewUnstartedServer(proxy)
	g.host = front.Listener.Addr().String()
	g.origin = "https://" + g.host
	front.StartTLS()
	defer front.Close()
	scratch := t.TempDir()
	opml := filepath.Join(scratch, "synthetic.opml")
	catMust(t, os.WriteFile(opml, []byte(`<opml><body><outline xmlUrl="https://import.invalid/feed"/></body></opml>`), 0600))
	// Much of this run is the page's own two-second polling and retry pauses.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	cmd := exec.CommandContext(ctx, "node", "../../tools/test-browser-forms.mjs", browser, front.URL, browserCaptureDir(t), opml, "/podcasts/"+publicID(testPodcastID), episode, deletionPath, "", paginationPath)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if posts.Load() != 31 {
		t.Fatalf("unexpected browser posts=%d", posts.Load())
	}
	if !contendedCover.Load() {
		t.Fatal("browser did not exercise contended cover")
	}
	dropResumeCheck(t, app.scheduler)
	assertBrowserSubscriptionAdmissions(t, app.scheduler)
	if deletionPolls.Load() < 3 {
		t.Fatal("browser did not retry and observe durable deletion completion")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 2)
	catMust(t, roots.catalogue.read(appCtx, func(q *sql.Conn) error {
		var count int
		if e := q.QueryRowContext(appCtx, `SELECT count(*) FROM episodes WHERE podcast_id=?`, paginationID).Scan(&count); e != nil {
			return e
		}
		if count != 2*episodePageSize+5 {
			t.Fatalf("pagination fixture changed: %d episodes", count)
		}
		return nil
	}))
	if _, e = os.Lstat(filepath.Join(anchorDir(roots.media), deletionFolder)); !os.IsNotExist(e) {
		t.Fatal("confirmed deletion retained podcast directory", e)
	}
}

// Populate the separate archive through ordinary feed admission. Include a
// date tie spanning one page and an undated group; all media stays pending.
func browserPaginationArchive(t *testing.T, ctx context.Context, r *archiveRoots) string {
	t.Helper()
	const source = "https://pagination.invalid/feed"
	var feed strings.Builder
	feed.WriteString(`<rss><channel><title>Pagination example</title>`)
	for i := 1; i <= 2*episodePageSize+5; i++ {
		fmt.Fprintf(&feed, `<item><title>Pagination item %03d</title><guid>page-item-%03d</guid><enclosure url="https://pagination.invalid/audio-%03d.mp3" type="audio/mpeg"/>`, i, i, i)
		if i <= episodePageSize+5 {
			feed.WriteString(`<pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>`)
		}
		feed.WriteString(`</item>`)
	}
	feed.WriteString(`</channel></rss>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != source {
			t.Fatal("unexpected pagination fixture request")
		}
		return syntheticResponse(req, []byte(feed.String()), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	return id
}

// Exercise the actual management routes with browser forms, not reconstructed HTML.
func TestRealBrowserRSSManagement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 2)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unsupported-content-type' WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	var episode string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY ordinal LIMIT 1`, testPodcastID).Scan(&episode)
	}))
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	second, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) { app = a; a.Client = client; a.scheduler = newScheduler(ctx, a) })
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 95*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "/podcasts/"+publicID(testPodcastID), episode, "/podcasts/"+publicID(second), "rss")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "rss_grants", 1)
	catalogueCount(t, r.catalogue, "rss_global", 1)
	catalogueCount(t, r.catalogue, "rss_podcasts", 0)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var label, id string
		e := q.QueryRowContext(ctx, `SELECT client_label,podcast_id FROM rss_grants`).Scan(&label, &id)
		if e == nil && (label != "Phone" || id != testPodcastID) {
			t.Fatal("wrong retained grant")
		}
		return e
	}))
	if len(app.scheduler.queue) != 1 || app.scheduler.queue[0].episode != episode {
		t.Fatal("wrong recheck admission")
	}
}

// The actual backup management page uses ordinary browser forms, including
// with scripts disabled. The fixture's isolated directory is deliberately not
// the service's production backup mount.
func TestRealBrowserBackup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	path := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) {
		app = a
		a.backup = newSnapshotScheduler(ctx, r, path, false)
	})
	defer func() { cancel(); app.backup.wg.Wait() }()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 55*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "", "", "", "backup")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	app.backup.wg.Wait()
	state, e := loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if state.Enabled || state.Keep != 0 || state.Zone != "Europe/Berlin" || state.Minute != 210 || state.Result != "success" || !state.Success.Valid {
		t.Fatal("wrong durable browser policy or result", state)
	}
	entries, e := os.ReadDir(filepath.Join(path, catalogueSnapshotDir))
	catMust(t, e)
	copies := 0
	for _, entry := range entries {
		if snapshotCandidateName(entry.Name()) {
			copies++
		}
	}
	if copies != 2 {
		t.Fatal("disabled policy unexpectedly pruned or created copies", copies)
	}
}

// Exercise the real network settings document and native forms, without
// upstream requests or application scripting. The initial review hold is
// the same durable state used by the restore seal.
func TestRealBrowserTrustedNetwork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{Name: "Synthetic range", CIDR: "10.0.0.0/24", Enabled: true}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE archive SET network_review_required=1`)
		return e
	}))
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) {
		a.Client = fixtureHTTP(func(*http.Request) (*http.Response, error) {
			t.Error("network settings contacted an upstream destination")
			return nil, errOutboundFetch
		})
	})
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 55*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "", "", "", "network")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if p.ReviewRequired || len(p.Rules) != 1 || p.Rules[0].Name != "Synthetic range" || !p.Rules[0].Enabled || p.Rules[0].CIDR != "10.0.0.0/24" {
		t.Fatal("wrong durable browser network policy")
	}
}

// Real cross-site browser redirects and cookie handling, with a synthetic
// signed OIDC provider. No injected cookies or authorization headers.
func TestRealBrowserOIDC(t *testing.T) {
	f := newOIDCFixture(t, false)
	_, port, e := net.SplitHostPort(f.server.Listener.Addr().String())
	catMust(t, e)
	f.server.URL = "https://localhost:" + port
	app := browserDocumentApp(t)
	app.Tmpl = loadTemplates(true)
	front := httptest.NewUnstartedServer(nil)
	origin := "https://" + front.Listener.Addr().String()
	f.callbackOrigin = origin
	cfg := oidcConfig(t, f)
	cfg.PublicOrigin = origin
	cfg.TrustedProxyIP = ""
	cfg.TLSCertFile = "fixture-only"
	cfg.TLSKeyFile = "fixture-only"
	g := oidcGate(t, cfg, f)
	// Trust the actual httptest certificate for this fixture only. Its
	// DNS SAN need not include localhost; the certificate remains verified.
	transport := f.server.Client().Transport.(*http.Transport).Clone()
	if len(f.server.Certificate().DNSNames) == 0 {
		t.Fatal("fixture certificate lacks DNS SAN")
	}
	transport.TLSClientConfig.ServerName = f.server.Certificate().DNSNames[0]
	g.oidc.client.Transport.(*oidcTransport).base = transport
	front.Config.Handler = g.middleware(app.routes())
	front.StartTLS()
	defer front.Close()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "../../tools/test-browser-forms.mjs", browser, front.URL, browserCaptureDir(t), "", "", "", "", "oidc", f.server.URL)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if f.exchanges.Load() != 1 {
		t.Fatal("unexpected number of OIDC token exchanges")
	}
	g.oidc.mu.Lock()
	defer g.oidc.mu.Unlock()
	if len(g.oidc.sessions) != 0 {
		t.Fatal("browser logout did not revoke session")
	}
}

// Public directory fixtures are injected server-side; the actual browser never
// contacts a directory or fetches a remote directory image.
func TestRealBrowserDirectory(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	var app *App
	var directoryCalls, feedCalls atomic.Int32
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) {
		app = a
		a.scheduler = newScheduler(ctx, a)
		a.directory = newDirectoryLookup(Config{DirectoryApple: "true"})
		a.directory.client.Transport = directoryTestTransport(func(req *http.Request) (*http.Response, error) {
			directoryCalls.Add(1)
			if req.URL.Host != "itunes.apple.com" || req.URL.Query().Get("term") != "Field Notes" || req.URL.Query().Get("country") != "DE" {
				t.Error("unexpected directory request")
			}
			return directoryTestResponse(req, 200, `{"results":[{"kind":"podcast","trackName":"Directory fixture title","feedUrl":"https://publisher.example/rss","artworkUrl100":"https://publisher.example/image.png"}]}`), nil
		})
		a.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			feedCalls.Add(1)
			if req.URL.String() == "https://publisher.example/direct" {
				return syntheticResponse(req, []byte(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Direct fixture title</title><itunes:author>Fixture Narrator</itunes:author><itunes:image href="https://publisher.example/cover.jpg"/><item><guid>d1</guid><title>Early</title><pubDate>Thu, 01 Feb 2024 00:00:00 GMT</pubDate><enclosure url="https://publisher.example/d1.mp3" type="audio/mpeg"/></item><item><guid>d2</guid><title>Later</title><pubDate>Fri, 01 Mar 2024 00:00:00 GMT</pubDate><enclosure url="https://publisher.example/d2.mp3" type="audio/mpeg"/><enclosure url="https://publisher.example/d2.flac" type="audio/flac"/></item></channel></rss>`), "application/rss+xml"), nil
			}
			if req.URL.String() != "https://publisher.example/rss" {
				t.Error("unexpected preview request")
			}
			return syntheticResponse(req, []byte(`<rss><channel><title>Original publisher title</title><item><guid>new-guid</guid><title>Episode</title><enclosure url="https://publisher.example/audio.mp3" type="audio/mpeg"/></item></channel></rss>`), "application/rss+xml"), nil
		})
	})
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "", "", "", "directory")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if directoryCalls.Load() != 1 || feedCalls.Load() != 2 || len(app.scheduler.queue) != 2 || app.scheduler.queue[0].locator != "https://publisher.example/rss" || app.scheduler.queue[1].locator != "https://publisher.example/direct" || app.scheduler.queue[0].audioFormat != "" || app.scheduler.queue[1].audioFormat != "flac" {
		t.Fatal("wrong browser directory/preview/confirmation work")
	}
	catalogueCount(t, r.catalogue, "podcasts", 1)
}

// Exercise the real filtered management view, the browser-owned theme cookie,
// and a resolved missing-file problem using the native verification worker.
func TestRealBrowserThemeAndScope(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, cfg, episode, path, _, original, _ := upstreamRepairFixture(t)
	status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, episode, 1<<30)
	catMust(t, e)
	if status != "missing" {
		t.Fatal("fixture did not record missing file")
	}
	// Restore an actual full backup with a saved trusted-network rule. The
	// restored canonical review flag, rather than a fabricated marker, drives
	// the checklist shown by the browser.
	policy, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, policy.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Enabled: true}))
	bundle := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, r.Close())
	catMust(t, backupArchive(ctx, cfg, bundle, false))
	base := t.TempDir()
	cfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
	cfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), cfg.MediaPermissionProfile)
	catMust(t, restoreArchive(ctx, cfg, bundle, false))
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	t.Cleanup(func() { _ = r.Close() })
	catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, filepath.Base(filepath.Dir(path)), filepath.Base(path)), original, os.FileMode(r.permissions.fileMode(false))))
	labelFixtureArchives(t, r.catalogue, 3, 3)
	var app *App
	var verifications atomic.Int32
	detail := "/podcasts/" + publicID(testPodcastID)
	g := newRSSNativeTLSConfigured(t, r, func(s *httptest.Server, a *App) {
		app = a
		a.scheduler = newScheduler(ctx, a)
		next := s.Config.Handler
		s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req)
			if req.Method == http.MethodPost && req.URL.Path == detail+"/verify" && req.Header.Get("Accept") == "application/json" {
				job, ok := a.scheduler.pop()
				if ok && job.kind == "refresh" {
					job, ok = a.scheduler.pop() // The check that Resume asked for.
				}
				if !ok || job.kind != "verify" || job.podcastID != testPodcastID {
					t.Error("unexpected verification job")
					return
				}
				a.scheduler.runJob(job)
				verifications.Add(1)
			}
		})
	})
	code, _, _ := g.exchange(t, "POST", "/labels", rssTestCredential{}, nil, url.Values{"action": {"create"}, "name": {"Synthetic scope"}})
	if code != 303 {
		t.Fatal("label creation failed", code)
	}
	labels := testAdminLabels(t, r.catalogue, "")
	if len(labels) != 1 {
		t.Fatal("unexpected labels")
	}
	label := labels[0].ID
	code, _, _ = g.exchange(t, "POST", detail+"/labels", rssTestCredential{}, nil, url.Values{"action": {"assign"}, "label": {label}})
	if code != 303 {
		t.Fatal("label assignment failed", code)
	}
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 75*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", detail, episode, "", "theme", label)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	if verifications.Load() != 1 {
		t.Fatal("verification not performed exactly once")
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if m.Paused {
		t.Fatal("resume not persisted")
	}
	view, e := readProblemOverview(ctx, app, "missing", "", label)
	catMust(t, e)
	if view.Matching != 0 {
		t.Fatal("problem remained after verification")
	}
}

// Actual native forms exercise the same authority as headless reconciliation.
// A fixed synthetic publisher supplies one conflict and a changed show image.
func TestRealBrowserReconciliation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	oldArt := independentArt(t, color.RGBA{R: 255, A: 255})
	newArt := independentArt(t, color.RGBA{B: 255, A: 255})
	const source = "https://example.invalid/feed"
	const target = "https://example.invalid/rotated?token=synthetic-source-marker"
	fixture := func(edition int) []byte {
		var b strings.Builder
		art := "old"
		if edition == 2 {
			art = "new"
		}
		fmt.Fprintf(&b, `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Synthetic reconciliation</title><itunes:image href="https://example.invalid/%s.png"/>`, art)
		for i := 0; i < 55; i++ {
			title := fmt.Sprintf("Recording %d", i)
			generation := edition
			if i == 54 && edition != 0 {
				title = "Distinct publication"
				generation = 1
			}
			fmt.Fprintf(&b, `<item><guid>private-identity-marker-%d-%d</guid><title>%s</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio/%d.mp3" length="%d" type="audio/mpeg"/></item>`, generation, i, title, i, len(raw))
		}
		b.WriteString(`</channel></rss>`)
		return []byte(b.String())
	}
	var current atomic.Int32
	var staleCalls, audioCalls, newArtCalls atomic.Int32
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/feed":
			return syntheticResponse(req, fixture(int(current.Load())), "application/rss+xml"), nil
		case "/rotated":
			return syntheticResponse(req, fixture(2), "application/rss+xml"), nil
		case "/stale":
			if staleCalls.Add(1) == 1 {
				return syntheticResponse(req, fixture(1), "application/rss+xml"), nil
			}
			return nil, fmt.Errorf("synthetic publisher unavailable")
		case "/old.png":
			return syntheticResponse(req, oldArt, "image/png"), nil
		case "/new.png":
			newArtCalls.Add(1)
			return syntheticResponse(req, newArt, "image/png"), nil
		case "/audio/0.mp3":
			audioCalls.Add(1)
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			return nil, fmt.Errorf("synthetic publisher unavailable")
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for i := 0; i < 10; i++ {
		done, e := acquireCompanion(ctx, r, client, id, newPassBudget())
		catMust(t, e)
		if done {
			break
		}
		if i == 9 {
			t.Fatal("companion queue not exhausted")
		}
	}
	current.Store(1)
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) { a.Client = client; a.scheduler = newScheduler(ctx, a) })
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "/podcasts/"+publicID(id), "", "", "reconciliation")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "episodes", 56)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 108)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 0)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if m.FeedURL != target || m.SourceGeneration != 1 || staleCalls.Load() != 2 || audioCalls.Load() != 1 || newArtCalls.Load() != 0 {
		t.Fatal("browser reconciliation changed wrong authority or fetched unapproved resources")
	}
	var deferred int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_declarations WHERE migration_deferred=1`).Scan(&deferred)
	}))
	if deferred != 0 {
		t.Fatal("explicit resource release did not persist")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Actual no-script administrator workflow, synthetic receiver at the transport
// boundary. The separate TLS fixture qualifies real receiver exchanges.
func TestRealBrowserNotifications(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, media := syntheticArchive(t)
	// Resolve the capture directory first: in capture mode it sets
	// PODCAIRN_PRIVATE_SCREENSHOTS, which selects the capture-only fixture.
	captureDir := browserCaptureDir(t)
	capture := os.Getenv("PODCAIRN_PRIVATE_SCREENSHOTS") != ""
	var coverPath string
	var original []byte
	if capture {
		var count atomic.Int32
		count.Store(1)
		var reject atomic.Bool
		client := nativeTestClient(t, ctx, &count, &reject)
		id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
		catMust(t, e)
		folder, e := catalogueFolder(ctx, r.catalogue, id)
		catMust(t, e)
		_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget())
		catMust(t, e)
		coverPath = filepath.Join(media, folder, coverFilename)
		original, e = os.ReadFile(coverPath)
		catMust(t, e)
		catMust(t, os.Remove(coverPath))
		status, _, e := verifyOwnedCover(ctx, r, id, maxCoverBytes)
		catMust(t, e)
		if status != "missing" {
			t.Fatal("fixture did not observe missing cover")
		}
		_, e = setCataloguePause(ctx, r, id, true, nil)
		catMust(t, e)
	}
	var calls, openings, recoveries atomic.Int32
	var worker *notificationWorker
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	g := newRSSNativeTLSConfigured(t, r, func(server *httptest.Server, a *App) {
		a.notifications = newNotificationWorker(workerCtx, a)
		worker = a.notifications
		if capture {
			a.scheduler = newScheduler(ctx, a)
		}
		// The native forms test checks exact revision/rate refusals, not a
		// random race with periodic catalogue reads. Serialize only synthetic
		// fixture requests and worker steps; production admission is unchanged.
		// A separate handler regression deliberately holds catalogue admission.
		var fixtureMu sync.Mutex
		h := server.Config.Handler
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			fixtureMu.Lock()
			defer fixtureMu.Unlock()
			h.ServeHTTP(w, req)
			// Execute only the actual admitted synthetic verification job.
			if capture && req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/verify") {
				if job, ok := a.scheduler.pop(); ok {
					a.scheduler.runJob(job)
				}
			}
		})
		worker.send = func(ctx context.Context, d notificationDestination, event notificationEvent, admit notificationAdmission) notificationResult {
			if _, e := admit(ctx, d); e != nil || d.Token != "synthetic-browser-notification" {
				t.Error("unexpected receiver admission")
				return notificationResult{Status: "destination-denied"}
			}
			if capture && event.Category == "integrity" {
				switch event.Transition {
				case "opening":
					openings.Add(1)
					// Restore only fixture bytes; explicit verification is still required.
					if e := os.WriteFile(coverPath, original, 0640); e != nil {
						t.Error(e)
						return notificationResult{Status: "destination-denied"}
					}
				case "recovery":
					recoveries.Add(1)
				default:
					t.Error("unexpected fixture transition")
				}
				return notificationResult{Status: "accepted"}
			}
			if event.Category != "test" {
				t.Error("unexpected fixture event")
				return notificationResult{Status: "destination-denied"}
			}
			if calls.Add(1) == 1 {
				return notificationResult{Status: "accepted"}
			}
			return notificationResult{Status: "authentication-rejected"}
		}
		go worker.runWithStep(func(_ time.Time) error {
			fixtureMu.Lock()
			defer fixtureMu.Unlock()
			return worker.step(time.Now())
		})
		t.Cleanup(func() { stopWorker(); <-worker.done })
		// Startup reconciliation must finish before the first browser request.
		readyDeadline := time.NewTimer(5 * time.Second)
		defer readyDeadline.Stop()
		readyPoll := time.NewTicker(5 * time.Millisecond)
		defer readyPoll.Stop()
		for !worker.ready.Load() {
			select {
			case <-readyPoll.C:
			case <-readyDeadline.C:
				t.Fatal("notification fixture worker did not become ready")
			case <-worker.done:
				t.Fatal("notification fixture worker exited before ready")
			}
		}
	})
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	limit := 60 * time.Second
	if capture {
		limit = 105 * time.Second
	}
	timeout, stop := context.WithTimeout(ctx, limit)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, captureDir, "", "", "", "", "notifications")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	// The browser has finished. Join the sender before the final nonblocking
	// catalogue read so a periodic reconciliation cannot contend with it.
	stopWorker()
	<-worker.done
	s, e := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, e)
	if capture && (openings.Load() != 1 || recoveries.Load() != 1) {
		t.Fatal("missing operational opening/recovery evidence")
	}
	if calls.Load() != 2 || s.Enabled || s.TestResult != "superseded" || s.LastSuccess.Valid || s.Destination.Token != "" {
		t.Fatal("browser test affected operational status or repeated")
	}
}

// Actual no-script preference edits and profile previews through the TLS gate.
func TestRealBrowserSettings(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	record, e := r.settings.read(t.Context())
	catMust(t, e)
	overrides := preferenceValues{"LOG_FORMAT": "json", "FEED_MAX_BYTES": "67108864"}
	_, active, e := resolveLocalPreferences(record.saved, overrides)
	catMust(t, e)
	r.configuration = r.configuration.withPreferences(active, record.revision)
	r.configuration.preferenceOverrides = overrides
	g := newRSSNativeTLS(t, r)
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "", "", "", "settings")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	pending, e := r.settings.read(t.Context())
	catMust(t, e)
	_, effective, e := resolveLocalPreferences(pending.saved, overrides)
	catMust(t, e)
	if effective.poll != 2*time.Hour || effective.reserve.absolute != 3<<30 || resourceProfile(effective.budgets) != "performance" || r.configuration.PollInterval != time.Hour || r.configuration.settingsRevision != record.revision {
		t.Fatal("wrong pending local preferences or live mutation")
	}
}

// Nothing that was entered but not sent may be lost, whatever refreshes a page.
func TestRealBrowserUnsentInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, episode, _, _, _, _ := upstreamRepairFixture(t)
	path := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) {
		app = a
		a.scheduler = newScheduler(ctx, a)
		a.backup = newSnapshotScheduler(ctx, r, path, false)
	})
	defer func() { cancel(); app.backup.wg.Wait() }()
	browser := os.Getenv("BROWSER_BIN")
	if browser == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	timeout, stop := context.WithTimeout(ctx, 160*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", browser, g.server.URL, browserCaptureDir(t), "", "/podcasts/"+publicID(testPodcastID), episode, "", "input")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
}

// dropResumeCheck removes the one feed check that Resume asked for.
func dropResumeCheck(t *testing.T, s *archiveScheduler) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.queue)
	s.queue = slices.DeleteFunc(s.queue, func(job schedulerJob) bool { return job.kind == "refresh" })
	if before-len(s.queue) != 1 {
		t.Fatalf("feed checks after Resume: got %d, want 1", before-len(s.queue))
	}
}
