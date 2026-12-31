package podcairn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "podcasts"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	app := &App{DataDir: dir, Client: newCheckedClient(ctx), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	return app, dir
}

// A real bound archive for management HTTP tests. The publisher snapshot is
// deliberately synthetic and no upstream network request is performed.
func nativeManagementApp(t *testing.T, feed string) (*App, string) {
	t.Helper()
	return nativeManagementAppWithPrivacy(t, feed, false)
}

func nativeManagementAppWithPrivacy(t *testing.T, feed string, strict bool) (*App, string) {
	t.Helper()
	r, _, _ := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://example.invalid/feed?token=synthetic-secret", strict)
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	return app, id
}

const nativeManagementFeed = `<rss><channel><title>Archive synthetic-secret</title><item><guid>synthetic-guid</guid><title>Recording</title><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`

func testGate(t *testing.T, app *App) *authGate {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hash")
	if err := SetPasswordFile(p, strings.NewReader("synthetic-password-long\n")); err != nil {
		t.Fatal(err)
	}
	g, err := managementGate(Config{ManagementMode: "basic", AuthUser: "test", AuthHashFile: p, PublicOrigin: "https://podcairn.invalid", TrustedProxyIP: "127.0.0.1", ListenAddr: "127.0.0.1:8080"})
	if err != nil {
		t.Fatal(err)
	}
	return g
}
func protectedRequest(method, path string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, "https://podcairn.invalid"+path, body)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-For", "192.0.2.1")
	r.Header.Set("Origin", "https://podcairn.invalid")
	r.SetBasicAuth("test", "synthetic-password-long")
	return r
}
func request(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type testSession struct {
	cookie *http.Cookie
	token  string
}

func sessionFor(t *testing.T, g *authGate) testSession {
	t.Helper()
	cookie, token, err := g.newSession(netip.MustParseAddr("192.0.2.1"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return testSession{cookie, token}
}
func postRequest(path string, session testSession, values url.Values) *http.Request {
	if values == nil {
		values = url.Values{}
	}
	values.Set("csrf", session.token)
	r := protectedRequest("POST", path, strings.NewReader(values.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(session.cookie)
	return r
}
func TestManagementFailsClosed(t *testing.T) {
	if _, err := managementGate(Config{ManagementMode: "basic"}); err == nil {
		t.Fatal("unconfigured basic accepted")
	}
	if g, err := managementGate(Config{ManagementMode: "headless"}); err != nil || g != nil {
		t.Fatal("headless not disabled")
	}
	if _, err := managementGate(Config{ManagementMode: "external", AuthUser: "test", PublicOrigin: "https://podcairn.invalid", ListenAddr: "0.0.0.0:8080", TrustedProxyIP: "127.0.0.1"}); err != nil {
		t.Fatal("explicit wildcard proxy bind rejected", err)
	}
}
func TestProtectedRouteInventory(t *testing.T) {
	// Provisional document sessions use exact routes and selected prefixes;
	// this classification is deliberately not the routing or auth allowlist.
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/add", true}, {"/add/", false}, {"/settings/network", true},
		{"/settings/network/", false}, {"/jobs", false}, {"/jobs/", true},
		{"/subscriptions/after/", true}, {"/subscriptions/after", false},
		{"/podcasts/synthetic", true}, {"/podcasts/synthetic/cover.jpg", false},
		{"/podcasts/synthetic/cover.jpg/", true}, {"/podcasts", false},
		{"/archive/synthetic/feed.xml", false}, {"/static/style.css", false},
	} {
		if got := managementDocument(tc.path); got != tc.want {
			t.Errorf("document classification %q: got %t, want %t", tc.path, got, tc.want)
		}
	}

	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	p := "/podcasts/" + publicID(id)
	for _, path := range []string{"/", "/add", p, p + "/cover.jpg", "/healthz", "/static/style.css", "/jobs/" + strings.Repeat("0", 32), "/opml/export", p + "/feed.xml", p + "/episodes/first.mp3"} {
		r := protectedRequest("GET", path, nil)
		r.Header.Del("Authorization")
		if w := request(h, r); w.Code != 401 {
			t.Fatalf("anonymous %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{"/podcasts", p + "/pause", p + "/resume", p + "/refresh", p + "/download-after", p + "/skip", p + "/skip/delete", p + "/source", "/opml/import", "/opml/export", p + "/delete", p + "/unsubscribe", p + "/resubscribe", p + "/remove-empty"} {
		r := protectedRequest("POST", path, nil)
		r.Header.Del("Authorization")
		if w := request(h, r); w.Code != 401 {
			t.Fatalf("anonymous POST %s: %d", path, w.Code)
		}
	}
	// A fresh client admission bucket for the authorized browser burst.
	g.mu.Lock()
	g.clients = map[netip.Addr]*clientLimit{}
	g.mu.Unlock()
	for _, path := range []string{"/", "/add", p, p + "/cover.jpg", "/healthz", "/static/style.css"} {
		w := request(h, protectedRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "synthetic-secret") || strings.Contains(w.Body.String(), "synthetic-guid") {
			t.Fatalf("protected route %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{p + "/feed.xml", p + "/episodes/first.mp3"} {
		if w := request(h, protectedRequest("GET", path, nil)); w.Code != 404 {
			t.Fatal("media route enabled")
		}
	}
	if w := request(h, postRequest(p+"/delete", session, nil)); w.Code != 400 {
		t.Fatal("deletion must refuse missing confirmation")
	}
	catalogueCount(t, app.Roots.catalogue, "episodes", 1)
	if w := request(h, protectedRequest("GET", "/podcasts/"+publicID("test"), nil)); w.Code != 404 {
		t.Fatal("legacy folder identity resolved as a native subscription")
	}
	if w := request(h, protectedRequest("GET", "/opml/export", nil)); w.Code != 405 {
		t.Fatal("export GET enabled")
	}
	if w := request(h, postRequest("/opml/export", session, nil)); w.Code != 200 || !strings.Contains(w.Body.String(), "synthetic-secret") {
		t.Fatal("authorized export failed")
	}
}
func TestProxyAndCSRF(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	before, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	p := "/podcasts/" + publicID(id) + "/pause"
	// Both server-rendered forms must carry the actual source generation,
	// including after source rotation; testing only constructed POSTs can miss
	// a lost generation in the presentation projection.
	for _, route := range []string{"/", "/podcasts/" + publicID(id)} {
		doc := testDocument(t, h, session, route)
		for name, value := range pauseForm(before, nil) {
			if doc.Code != 200 || !strings.Contains(doc.Body.String(), `name="`+name+`" value="`+value[0]+`"`) {
				t.Fatalf("rendered form omitted generation %s", name)
			}
		}
	}
	for _, modify := range []func(*http.Request){func(r *http.Request) { r.RemoteAddr = "192.0.2.2:1234" }, func(r *http.Request) { r.Host = "other.invalid" }, func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "http") }, func(r *http.Request) { r.Header.Set("Origin", "https://other.invalid") }, func(r *http.Request) { r.Header.Add("X-Forwarded-For", "192.0.2.2") }} {
		r := postRequest(p, session, pauseForm(before, nil))
		modify(r)
		if w := request(h, r); w.Code != 403 {
			t.Fatalf("bad boundary accepted: %d", w.Code)
		}
	}
	if w := request(h, postRequest(p, testSession{session.cookie, "wrong"}, nil)); w.Code != 403 {
		t.Fatal("CSRF accepted")
	}
	if w := request(h, postRequest(p, session, pauseForm(before, nil))); w.Code != 303 {
		t.Fatalf("pause: %d", w.Code)
	}
	m, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	if !m.Paused || m.Generation != before.Generation+1 {
		t.Fatal("pause not durable")
	}
	// Replaying a submitted desired-state form must not reverse the state or
	// invalidate its generation. Resume is a separate authenticated action.
	if w := request(h, postRequest(p, session, pauseForm(before, nil))); w.Code != 303 {
		t.Fatalf("repeated pause: %d", w.Code)
	}
	paused, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	if !paused.Paused || paused.Generation != m.Generation {
		t.Fatal("repeated pause changed state or generation")
	}
	resume := "/podcasts/" + publicID(id) + "/resume"
	if w := request(h, postRequest(resume, testSession{session.cookie, "wrong"}, nil)); w.Code != 403 {
		t.Fatal("resume accepted wrong CSRF")
	}
	for range 2 {
		if w := request(h, postRequest(resume, session, pauseForm(paused, nil))); w.Code != 303 {
			t.Fatalf("resume: %d", w.Code)
		}
	}
	resumed, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	if resumed.Paused || resumed.Generation != m.Generation+1 {
		t.Fatal("resume not idempotent")
	}
	if w := request(h, postRequest(p, session, pauseForm(before, nil))); w.Code != 409 {
		t.Fatal("stale conflicting pause accepted", w.Code)
	}
	if w := request(h, postRequest(p, session, nil)); w.Code != 400 {
		t.Fatal("unbound pause accepted", w.Code)
	}
	r := protectedRequest("POST", p, strings.NewReader(strings.Repeat("x", maxFormBytes+1)))
	r.AddCookie(session.cookie)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := request(h, r); w.Code != 413 {
		t.Fatal("oversize form accepted")
	}
	r = protectedRequest("GET", "/healthz", nil)
	r.Header.Set("X-Large", strings.Repeat("x", maxHeaderBytes))
	if w := request(h, r); w.Code != 431 {
		t.Fatal("oversize header accepted")
	}
}
func TestAcquisitionRuleIdentityAcrossStaleForms(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	path := "/podcasts/" + publicID(testPodcastID)
	for _, pattern := range []string{"first-synthetic", "second-synthetic", "third-synthetic"} {
		if w := request(h, postRequest(path+"/skip", session, url.Values{"pattern": {pattern}})); w.Code != 303 {
			t.Fatal("add rule", w.Code)
		}
	}
	before, e := loadCatalogueMeta(ctx, app.Roots.catalogue, testPodcastID)
	catMust(t, e)
	if len(before.RuleIDs) != 3 {
		t.Fatal("missing identifiers")
	}
	remove := func(rule string) int {
		return request(h, postRequest(path+"/skip/delete", session, url.Values{"rule": {rule}})).Code
	}
	if remove(before.RuleIDs[0]) != 303 || remove(before.RuleIDs[0]) != 400 {
		t.Fatal("removed identifier can be replayed")
	}
	if remove(before.RuleIDs[1]) != 303 {
		t.Fatal("stale position prevented deletion of intended rule")
	}
	after, e := loadCatalogueMeta(ctx, app.Roots.catalogue, testPodcastID)
	catMust(t, e)
	if len(after.RuleIDs) != 1 || after.RuleIDs[0] != before.RuleIDs[2] || after.SkipPatterns[0] != "third-synthetic" || after.Generation != before.Generation+2 {
		t.Fatal("wrong rule removed or generation changed")
	}
	req := protectedRequest("GET", path, nil)
	req.AddCookie(session.cookie)
	page := request(h, req)
	if page.Code != 200 || strings.Contains(page.Body.String(), "third-synthetic") || !strings.Contains(page.Body.String(), `name="rule" value="`+after.RuleIDs[0]+`"`) {
		t.Fatal("rule form failed to preserve identity or disclosed expression")
	}
}

func TestQueuedManagementAndRotation(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	id, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title></channel></rss>`), "application/rss+xml"), nil
	}), "https://example.invalid/feed")
	catMust(t, e)
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://new.invalid/feed" {
			t.Fatal("stale job contacted upstream")
		}
		return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title></channel></rss>`), "application/rss+xml"), nil
	}), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	p := "/podcasts/" + publicID(id)
	if w := request(h, postRequest(p+"/refresh", session, nil)); w.Code != 202 {
		t.Fatalf("refresh: %d", w.Code)
	}
	if _, ok := app.Heartbeat.LastPolled(id); ok {
		t.Fatal("false heartbeat")
	}
	if w := request(h, postRequest(p+"/refresh", session, nil)); w.Code != 202 || len(app.scheduler.queue) != 1 {
		t.Fatal("refresh not coalesced")
	}
	preview := request(h, postRequest(p+"/source", session, currentPauseForm(t, r.catalogue, id, url.Values{"url": {"https://new.invalid/feed"}, "confirm": {"yes"}, "mode": {"rotate"}})))
	if preview.Code != 303 {
		t.Fatalf("preview: %d %s", preview.Code, preview.Body.String())
	}
	target := preview.Header().Get("Location")
	if w := request(h, postRequest(target, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 303 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if m.SourceGeneration != before.SourceGeneration+1 || m.Generation != before.Generation+2 || m.FeedURL != "https://new.invalid/feed" {
		t.Fatal("rotation not durable")
	}
	job, _ := app.scheduler.pop()
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(job.id) != "failed" {
		t.Fatal("stale job completed")
	}
	if w := request(h, postRequest(p+"/skip", session, url.Values{"pattern": {"["}})); w.Code != 400 {
		t.Fatal("invalid regex accepted")
	}
	if w := request(h, postRequest(p+"/skip", session, url.Values{"pattern": {"(?i)trailer"}})); w.Code != 303 {
		t.Fatal("valid filter rejected")
	}
	m, e = loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if w := request(h, postRequest(p+"/skip/delete", session, url.Values{"rule": {m.RuleIDs[0]}})); w.Code != 303 {
		t.Fatal("remove filter failed")
	}
	if w := request(h, postRequest(p+"/download-after", session, currentPauseForm(t, r.catalogue, id, url.Values{"date": {"2025-01-01"}}))); w.Code != 303 {
		t.Fatal("date failed")
	}
	unlock := lockPodcast(id)
	defer unlock()
	if w := request(h, postRequest(p+"/download-after", session, currentPauseForm(t, r.catalogue, id, url.Values{"date": {"2025-02-01"}}))); w.Code != 409 {
		t.Fatal("busy edit did not return promptly")
	}
	if w := request(h, postRequest(p+"/pause", session, currentPauseForm(t, r.catalogue, id, nil))); w.Code != 303 {
		t.Fatal("busy pause not saved")
	}
}

// A test or accidental construction without a bound catalogue cannot create
// a second filesystem archive or perform an upstream management operation.
func TestUnboundSchedulerCannotMutate(t *testing.T) {
	app, dir := testApp(t)
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		t.Fatal("unbound job contacted upstream")
		return nil, nil
	})
	ids, e := app.scheduler.enqueue([]schedulerJob{{kind: "add", locator: "https://example.invalid/feed"}, {kind: "refresh", podcastID: "synthetic"}})
	catMust(t, e)
	for _, id := range ids {
		j, ok := app.scheduler.pop()
		if !ok || j.id != id {
			t.Fatal("missing queued job")
		}
		app.scheduler.runJob(j)
		if app.scheduler.jobStatus(id) != "failed" {
			t.Fatal("unbound job not refused")
		}
	}
	entries, e := os.ReadDir(filepath.Join(dir, "podcasts"))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("unbound scheduler created archive")
	}
}

func TestUnboundHTTPManagementCannotMutate(t *testing.T) {
	app, dir := testApp(t)
	// These are foreign historical-looking files, not a second archive
	// implementation. Unbound management must not interpret or change them.
	pd := filepath.Join(dir, "podcasts", "test")
	catMust(t, os.Mkdir(pd, 0700))
	const metaFilename, indexFilename = ".podcairn.meta.json", ".podcairn.index.json"
	before := []byte(`{"title":"Foreign synthetic metadata"}`)
	index := []byte(`{"episodes":[{"filename":"foreign.mp3"}]}`)
	catMust(t, os.WriteFile(filepath.Join(pd, metaFilename), before, 0600))
	catMust(t, os.WriteFile(filepath.Join(pd, indexFilename), index, 0600))
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		t.Fatal("unbound HTTP management contacted upstream")
		return nil, nil
	})
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	p := "/podcasts/" + publicID("test")
	for _, tc := range []struct {
		path   string
		values url.Values
	}{
		{p + "/pause", nil},
		{p + "/resume", nil},
		{p + "/refresh", nil},
		{p + "/download-after", url.Values{"date": {"2025-01-01"}}},
		{p + "/skip", url.Values{"pattern": {"trailer"}}},
		{p + "/skip/delete", url.Values{"index": {"0"}}},
		{p + "/source", url.Values{"url": {"https://example.invalid/rotated"}, "confirm": {"yes"}, "mode": {"rotate"}}},
		{p + "/source", url.Values{"url": {"https://example.invalid/new"}, "confirm": {"yes"}, "mode": {"new"}}},
		{"/podcasts", url.Values{"url": {"https://example.invalid/new"}}},
	} {
		if w := request(h, postRequest(tc.path, session, tc.values)); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unbound mutation %s: %d", tc.path, w.Code)
		}
	}
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	catMust(t, m.WriteField("csrf", session.token))
	f, e := m.CreateFormFile("opml", "synthetic.opml")
	catMust(t, e)
	_, e = io.WriteString(f, `<opml><body><outline xmlUrl="https://example.invalid/feed"/></body></opml>`)
	catMust(t, e)
	catMust(t, m.Close())
	req := protectedRequest("POST", "/opml/import", &b)
	req.Header.Set("Content-Type", m.FormDataContentType())
	req.AddCookie(session.cookie)
	if w := request(h, req); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unbound import: %d", w.Code)
	}
	for _, path := range []string{"/", p, p + "/cover.jpg", "/healthz"} {
		if w := request(h, protectedRequest("GET", path, nil)); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unbound catalogue read %s: %d", path, w.Code)
		}
	}
	if w := request(h, postRequest("/opml/export", session, nil)); w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Disposition") != "" {
		t.Fatal("unbound catalogue export not refused")
	}
	repairBytes(t, filepath.Join(pd, metaFilename), before)
	repairBytes(t, filepath.Join(pd, indexFilename), index)
	if len(app.scheduler.queue) != 0 {
		t.Fatal("unbound mutation queued work")
	}
}

// A new address that can't be subscribed now doesn't pause the old podcast.
func TestReplacementNeedsRoomInQueue(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h, session := g.middleware(app.routes()), sessionFor(t, g)
	var jobs []schedulerJob
	for i := range app.budgets.effective().QueueJobs {
		jobs = append(jobs, schedulerJob{kind: "add", locator: fmt.Sprintf("https://example.invalid/%d", i)})
	}
	_, e := app.scheduler.enqueue(jobs)
	catMust(t, e)
	replace := func(code int, paused bool) {
		t.Helper()
		w := request(h, postRequest("/podcasts/"+publicID(id)+"/source", session, currentPauseForm(t, app.Roots.catalogue, id, url.Values{"url": {"https://example.invalid/new"}, "confirm": {"yes"}, "mode": {"new"}})))
		m, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
		catMust(t, e)
		if w.Code != code || m.Paused != paused {
			t.Fatal(w.Code, m.Paused, w.Body.String())
		}
	}
	replace(http.StatusServiceUnavailable, false)
	app.scheduler.mu.Lock()
	app.scheduler.queue = app.scheduler.queue[1:]
	app.scheduler.mu.Unlock()
	// The last place is kept while the request changes the old podcast.
	release, ok := app.scheduler.reserve()
	if !ok {
		t.Fatal("no place")
	}
	other := []schedulerJob{{kind: "add", locator: "https://example.invalid/other"}}
	if _, e = app.scheduler.enqueue(other); !errors.Is(e, errQueueBusy) {
		t.Fatal("the reserved place was given away", e)
	}
	replace(http.StatusServiceUnavailable, false)
	other[0].placed = true
	_, e = app.scheduler.enqueue(other)
	catMust(t, e)
	release()
	app.scheduler.mu.Lock()
	app.scheduler.queue = app.scheduler.queue[1:]
	app.scheduler.mu.Unlock()
	replace(http.StatusAccepted, true)
	if app.scheduler.reserved != 0 {
		t.Fatal("a place stays reserved")
	}
}

func TestOPMLImportQueued(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	_ = m.WriteField("csrf", session.token)
	f, _ := m.CreateFormFile("opml", "synthetic.opml")
	_, _ = io.WriteString(f, `<opml><body><outline xmlUrl="https://example.invalid/feed"/></body></opml>`)
	m.Close()
	r := protectedRequest("POST", "/opml/import", &b)
	r.Header.Set("Content-Type", m.FormDataContentType())
	r.AddCookie(session.cookie)
	if w := request(h, r); w.Code != 202 || len(app.scheduler.queue) != 1 {
		t.Fatalf("import: %d", w.Code)
	}
}
func TestExternalIdentity(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g, err := managementGate(Config{ManagementMode: "external", AuthUser: "test", PublicOrigin: "https://podcairn.invalid", TrustedProxyIP: "127.0.0.1", ListenAddr: "127.0.0.1:8080"})
	if err != nil {
		t.Fatal(err)
	}
	h := g.middleware(app.routes())
	r := protectedRequest("GET", "/healthz", nil)
	if w := request(h, r); w.Code != 401 {
		t.Fatal("missing external identity accepted")
	}
	r.Header.Set("X-PodCairn-User", "test")
	if w := request(h, r); w.Code != 200 {
		t.Fatal("valid identity rejected")
	}
	r.RemoteAddr = "192.0.2.2:1234"
	if w := request(h, r); w.Code != 403 {
		t.Fatal("untrusted external identity accepted")
	}
}

func pauseForm(m PodcastMeta, v url.Values) url.Values {
	if v == nil {
		v = url.Values{}
	}
	v.Set("generation", strconv.FormatUint(m.Generation, 10))
	v.Set("source-generation", strconv.FormatUint(m.SourceGeneration, 10))
	return v
}
func currentPauseForm(t *testing.T, c *catalogue, id string, v url.Values) url.Values {
	t.Helper()
	m, e := loadCatalogueMeta(t.Context(), c, id)
	catMust(t, e)
	return pauseForm(m, v)
}

func TestConsequentialSettingsRejectStaleForms(t *testing.T) {
	for _, group := range []string{"retirement", "cutoff", "source"} {
		t.Run(group, func(t *testing.T) {
			app, id := nativeManagementApp(t, nativeManagementFeed)
			g := testGate(t, app)
			h := g.middleware(app.routes())
			session := sessionFor(t, g)
			ctx := t.Context()
			base := "/podcasts/" + publicID(id)
			meta := func() PodcastMeta { m, e := loadCatalogueMeta(ctx, app.Roots.catalogue, id); catMust(t, e); return m }
			form := func(action string, values url.Values) url.Values {
				t.Helper()
				m := meta()
				for _, page := range []string{base, "/"} {
					// Home renders retirement controls; detail renders the remaining settings.
					if page == "/" && action != "unsubscribe" && action != "resubscribe" {
						continue
					}
					w := request(h, protectedRequest("GET", page, nil))
					if w.Code != 200 {
						t.Fatal("GET", page, w.Code)
					}
					body := w.Body.String()
					i := strings.Index(body, `action="`+base+"/"+action+`"`)
					if i < 0 {
						t.Fatal("missing action", action, page)
					}
					body = body[i:]
					end := strings.Index(body, "</form>")
					if end < 0 {
						t.Fatal("missing form end")
					}
					body = body[:end]
					if !strings.Contains(body, `name="generation" value="`+strconv.FormatUint(m.Generation, 10)+`"`) || !strings.Contains(body, `name="source-generation" value="`+strconv.FormatUint(m.SourceGeneration, 10)+`"`) {
						t.Fatal("missing expected state", action, page)
					}
				}
				return pauseForm(m, values)
			}
			post := func(action string, v url.Values, want int) {
				t.Helper()
				w := request(h, postRequest(base+"/"+action, session, v))
				if w.Code != want {
					t.Fatalf("%s status %d want %d: %s", action, w.Code, want, w.Body.String())
				}
			}
			switch group {
			case "retirement":
				post("unsubscribe", nil, 400)
				retire := form("unsubscribe", nil)
				post("unsubscribe", retire, 303)
				before := meta()
				post("unsubscribe", retire, 303)
				if m := meta(); m.Generation != before.Generation || !m.Retired || !m.Paused {
					t.Fatal("duplicate retirement changed state")
				}
				oldResume := form("resubscribe", nil)
				post("resubscribe", oldResume, 303)
				post("unsubscribe", form("unsubscribe", nil), 303)
				before = meta()
				post("resubscribe", oldResume, 409)
				if m := meta(); !m.Retired || !m.Paused || m.Generation != before.Generation {
					t.Fatal("stale resubscribe changed state")
				}
				post("resubscribe", form("resubscribe", nil), 303)
			case "cutoff":
				staleCutoff := form("download-after", url.Values{"date": {"2020-01-01"}})
				newCutoff := form("download-after", url.Values{"date": {"2026-01-01"}})
				post("download-after", newCutoff, 303)
				before := meta()
				post("download-after", newCutoff, 303)
				post("download-after", staleCutoff, 409)
				if m := meta(); m.Generation != before.Generation || m.DownloadAfter == nil || m.DownloadAfter.Format("2006-01-02") != "2026-01-01" {
					t.Fatal("stale or duplicate cutoff changed state")
				}
				staleClear := form("download-after", url.Values{"clear": {"1"}})
				post("download-after", form("download-after", url.Values{"date": {"2026-02-01"}}), 303)
				post("download-after", staleClear, 409)
				clear := form("download-after", url.Values{"clear": {"1"}})
				post("download-after", clear, 303)
				before = meta()
				post("download-after", clear, 303)
				if m := meta(); m.DownloadAfter != nil || m.Generation != before.Generation {
					t.Fatal("clear duplicate changed state")
				}
			case "source":
				source := func(locator, mode string) url.Values {
					return form("source", url.Values{"url": {locator}, "mode": {mode}, "confirm": {"yes"}})
				}
				staleSource := source("https://old.example.invalid/feed", "rotate")
				staleNew := source("https://new-subscription.example.invalid/feed", "new")
				rotation := source("https://new.example.invalid/feed", "rotate")
				preview := request(h, postRequest(base+"/source", session, rotation))
				if preview.Code != 303 {
					t.Fatal("source preview", preview.Code, preview.Body.String())
				}
				target := preview.Header().Get("Location")
				if w := request(h, postRequest(target, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 303 {
					t.Fatal("source confirm", w.Code, w.Body.String())
				}
				before := meta()
				if w := request(h, postRequest(target, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 409 {
					t.Fatal("confirmation replay", w.Code)
				}
				post("source", rotation, 409)
				post("source", staleSource, 409)
				post("source", staleNew, 409)
				if m := meta(); m.FeedURL != before.FeedURL || m.Generation != before.Generation || m.SourceGeneration != before.SourceGeneration || m.Paused || len(app.scheduler.queue) != 0 {
					t.Fatal("stale source changed archive or queued subscription")
				}
				freshNew := source("https://new-subscription.example.invalid/feed", "new")
				post("source", freshNew, 202)
				post("source", freshNew, 409)
				if m := meta(); !m.Paused || m.FeedURL != before.FeedURL || len(app.scheduler.queue) != 1 {
					t.Fatal("confirmed distinct subscription not queued exactly once")
				}
			}
		})
	}
}
