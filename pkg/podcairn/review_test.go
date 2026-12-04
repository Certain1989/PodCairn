package podcairn

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogem/id3v2/v2"
)

func TestInterruptedPublicationSurvivesRotationAndRestart(t *testing.T) {
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	dir := PodcastDir(root, "test")
	payload, err := os.ReadFile("testdata/episode.mp3")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	gen := uint64(0)
	date := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	ep := EpisodeEntry{GUID: "synthetic-identity", IdentityKind: "guid", Title: "First recording", PubDate: date, EnclosureLength: int64(len(payload)), EnclosureURL: srv.URL + "/media", ConfirmedGeneration: &gen}
	if err := SaveIndex(dir, &EpisodeIndex{Episodes: []EpisodeEntry{ep}}); err != nil {
		t.Fatal(err)
	}
	meta, pending, err := pendingSnapshot(root, "test")
	if err != nil || pending == nil {
		t.Fatal("pending snapshot missing", err)
	}
	p, err := prepareEpisode(context.Background(), srv.Client(), dir, pending, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	calls := 0
	save := func(dir string, idx *EpisodeIndex) error {
		calls++
		if calls == 1 {
			return SaveIndex(dir, idx)
		}
		data, e := encodeLegacyIndex(idx)
		if e != nil {
			return e
		}
		// Inject failure in the actual index writer after the final link.
		return writeLegacyJSONWithFault(filepath.Join(dir, indexFilename), data, func(step string) error {
			if step == "write" {
				return errors.New("injected write failure")
			}
			return nil
		})
	}
	if err := commitPreparedWithSave(context.Background(), root, "test", meta, pending, p, save); err == nil || calls != 2 {
		t.Fatal("false success")
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Episodes[0].Filename != "" || idx.Episodes[0].ReservedFilename != p.filename || idx.Episodes[0].HeldReason != "publication-uncertain" {
		t.Fatal("interrupted publication not held")
	}
	final := filepath.Join(dir, p.filename)
	before, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !rotateSource(m, "https://rotated.invalid/feed") {
		t.Fatal("rotation rejected")
	}
	m.Generation++
	if err := SaveMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	feed := &RSSFeed{Channel: RSSChannel{Items: []RSSItem{{GUID: ep.GUID, Title: ep.Title, PubDate: date.Format(time.RFC1123Z), Enclosure: RSSEnclosure{URL: "https://rotated.invalid/media", Length: fmt.Sprint(len(payload))}}}}}
	if _, err := mergeLegacyFeed(m, idx, feed); err != nil {
		t.Fatal(err)
	}
	if err := SaveIndex(dir, idx); err != nil {
		t.Fatal(err)
	}
	binding, err := provisionLegacyRoot(root, false)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r, err := acquireLegacyRoot(root, false, binding)
		if err != nil {
			t.Fatal(err)
		}
		_, candidate, e := pendingSnapshot(r.anchor(), "test")
		r.Close()
		if e != nil || candidate != nil {
			t.Fatal("orphan retried after restart", e)
		}
	}
	after, err := os.ReadFile(final)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("original final changed")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.mp3"))
	if err != nil || len(files) != 1 {
		t.Fatal("second final created")
	}
}

func TestMetadataFaultBoundariesHoldUncertainGeneration(t *testing.T) {
	for _, step := range []string{"write", "file-sync", "close", "marker-sync", "rename", "parent-sync"} {
		t.Run(step, func(t *testing.T) {
			_, root := testApp(t)
			seedPodcast(t, root, "test")
			dir := PodcastDir(root, "test")
			path := filepath.Join(dir, metaFilename)
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			m, err := LoadMeta(dir)
			if err != nil {
				t.Fatal(err)
			}
			m.Paused = true
			m.Generation++
			// Use the exact normal encoder; only the selected write operation fails.
			other := t.TempDir()
			if err := SaveMeta(other, m); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(other, metaFilename))
			if err != nil {
				t.Fatal(err)
			}
			if err := writeLegacyJSONWithFault(path, data, func(s string) error {
				if s == step {
					return errors.New("injected failure")
				}
				return nil
			}); err == nil {
				t.Fatal("false metadata success")
			}
			uncertain := step == "marker-sync" || step == "rename" || step == "parent-sync"
			actual, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if step != "parent-sync" && !bytes.Equal(old, actual) {
				t.Fatal("pre-rename failure changed old bytes")
			}
			if step == "parent-sync" && !bytes.Equal(data, actual) {
				t.Fatal("post-rename fault not exercised")
			}
			binding, err := provisionLegacyRoot(root, false)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				r, err := acquireLegacyRoot(root, false, binding)
				if err != nil {
					t.Fatal(err)
				}
				pd := PodcastDir(r.anchor(), "test")
				loaded, e := LoadMeta(pd)
				if uncertain {
					if !errors.Is(e, errMetadataUncertain) {
						t.Fatal("uncertain generation readable", e)
					}
					if err := SaveMeta(pd, m); !errors.Is(err, errMetadataUncertain) {
						t.Fatal("uncertain metadata replaced", err)
					}
				} else if e != nil || loaded.Generation != 0 || loaded.Paused {
					t.Fatal("old generation not preserved", e)
				}
				r.Close()
			}
		})
	}
}

func TestActualLinkFaultBoundaries(t *testing.T) {
	for _, step := range []string{"link", "parent-sync"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			s, err := newLegacyStage(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.dir.Name(), "final.mp3"), []byte("synthetic-stage"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.publishWithFault(context.Background(), "final.mp3", "episode.mp3", func(s string) error {
				if s == step {
					return errors.New("injected fault")
				}
				return nil
			}); err == nil {
				t.Fatal("false publication success")
			}
			if err := s.closeOwned("final.mp3"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "episode.mp3"))
			if step == "link" {
				if !os.IsNotExist(err) {
					t.Fatal("link occurred despite fault")
				}
			} else if err != nil || string(data) != "synthetic-stage" {
				t.Fatal("uncertain final lost")
			}
		})
	}
}

func TestGUIDlessNamespacesAndRepeatedConflict(t *testing.T) {
	dir := t.TempDir()
	m := &PodcastMeta{FeedURL: "https://example.invalid/feed"}
	idx := &EpisodeIndex{}
	const locator = "https://example.invalid/media"
	date := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	a := RSSItem{Title: "Recording", PubDate: date.Format(time.RFC1123Z), Enclosure: RSSEnclosure{URL: locator, Length: "100"}}
	b := a
	b.GUID = locator
	feed := &RSSFeed{Channel: RSSChannel{Items: []RSSItem{a, b}}}
	if _, err := mergeLegacyFeed(m, idx, feed); err != nil || len(idx.Episodes) != 2 {
		t.Fatal("namespaces collapsed", err)
	}
	if idx.Episodes[0].IdentityKind != "locator" || idx.Episodes[1].IdentityKind != "guid" {
		t.Fatal("provenance absent")
	}
	idx.Episodes[0].Filename = "old.mp3"
	idx.Episodes[0].DownloadedAt = date
	idx.Episodes[0].FileSize = 100
	changed := a
	changed.Title = "Other recording"
	changed.PubDate = ""
	feed.Channel.Items = []RSSItem{changed, b}
	for range 2 {
		if err := SaveIndex(dir, idx); err != nil {
			t.Fatal(err)
		}
		var err error
		idx, err = LoadIndex(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mergeLegacyFeed(m, idx, feed); err != nil {
			t.Fatal(err)
		}
		if len(idx.Episodes) != 3 || idx.Episodes[0].Filename != "old.mp3" || idx.Episodes[0].HeldReason == "" || idx.Episodes[2].HeldReason == "" || idx.Episodes[1].HeldReason != "" {
			t.Fatal("guidless conflict lost or re-bound")
		}
	}
	old := &EpisodeIndex{Episodes: []EpisodeEntry{{GUID: locator, EnclosureURL: locator, Filename: "legacy.mp3", Title: a.Title, PubDate: date}}}
	if _, err := mergeLegacyFeed(m, old, &RSSFeed{Channel: RSSChannel{Items: []RSSItem{a, b}}}); err != nil || len(old.Episodes) != 3 {
		t.Fatal("old fallback provenance guessed", err)
	}
	for _, ep := range old.Episodes {
		if ep.HeldReason != "legacy-guid-provenance-uncertain" {
			t.Fatal("legacy uncertainty not held")
		}
	}
}

func TestCredentialCrossFieldAndSlugRedaction(t *testing.T) {
	m := &PodcastMeta{FeedURL: "https://example.invalid/feed", Title: "synthetic-path-token", Author: "synthetic%2Dpath%2Dtoken"}
	ep := EpisodeEntry{GUID: "synthetic-guid", Title: "synthetic-query-token", EnclosureURL: "https://media.invalid/one.mp3"}
	other := EpisodeEntry{GUID: "another-id", Title: "Other", EnclosureURL: "https://media.invalid/synthetic-path-token/audio?key=synthetic-query-token"}
	idx := &EpisodeIndex{Episodes: []EpisodeEntry{ep, other}}
	classifyMetadata(m, idx)
	if podcastLabel(m) != "Podcast" || episodeLabel(m, &ep) != "Episode" || publicText(m, m.Author, "") != "" || publicFolderName(m) != "podcast" {
		t.Fatal("cross-field secret label survived")
	}
	src := copyTestMP3(t, t.TempDir())
	tagged, err := tagScratch(t, src, m, &ep)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := id3v2.Open(tagged, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tag.Close()
	if tag.Album() != "Podcast" || tag.Title() != "Episode" || tag.Artist() != "" {
		t.Fatal("tag readback leaks")
	}
	m.Title = "Synthetic Path Token"
	if publicFolderName(m) != "podcast" {
		t.Fatal("slug transformed private path component")
	}
	const feed = `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>synthetic-path-token</title><itunes:author>synthetic-query-token</itunes:author><item><guid>synthetic-guid</guid><title>synthetic-query-token</title><enclosure url="https://media.invalid/one.mp3" type="audio/mpeg"/></item><item><guid>another-id</guid><title>Other</title><enclosure url="https://media.invalid/synthetic-path-token/audio?key=synthetic-query-token" type="audio/mpeg"/></item></channel></rss>`
	// Strict mode protects arbitrary path components as the former legacy
	// classifier did. Descriptive mode deliberately permits ordinary path
	// words, but recognizes explicit credential markers and query secrets.
	for _, tc := range []struct {
		name   string
		strict bool
		feed   string
	}{
		{"strict", true, feed},
		{"descriptive", false, strings.Replace(feed, "/synthetic-path-token/audio", "/token/synthetic-path-token/audio", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, id := nativeManagementAppWithPrivacy(t, tc.feed, tc.strict)
			meta, e := loadCatalogueMeta(context.Background(), app.Roots.catalogue, id)
			catMust(t, e)
			if meta.descriptiveMetadata == tc.strict {
				t.Fatal("privacy mode not persisted")
			}
			g := testGate(t, app)
			h := g.middleware(app.routes())
			for _, path := range []string{"/", "/podcasts/" + publicID(id)} {
				w := request(h, protectedRequest("GET", path, nil))
				if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-path-token") || strings.Contains(w.Body.String(), "synthetic-query-token") {
					t.Fatal("view leaks or unavailable", path, w.Code)
				}
			}
			w := request(h, postRequest("/opml/export", sessionFor(t, g), nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-path-token") || strings.Contains(w.Body.String(), "synthetic-query-token") {
				t.Fatal("export label leaks or unavailable", w.Code)
			}
		})
	}
}

func TestProvisionedBindingAndPortableAliases(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		if err := os.Mkdir(filepath.Join(d, podcastsDir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	id, err := provisionLegacyRoot(a, false)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := acquireLegacyRoot(b, false, id); err == nil {
		r.Close()
		t.Fatal("unprovisioned lookalike accepted")
	}
	other, err := provisionLegacyRoot(b, false)
	if err != nil || other == id {
		t.Fatal("binding not distinct", err)
	}
	if r, err := acquireLegacyRoot(b, false, id); err == nil {
		r.Close()
		t.Fatal("wrong provisioned root accepted")
	}
	for _, slug := range []string{"Case", "case", "Cafe\u0301", "Caf\u00e9", "safe"} {
		seedPodcast(t, a, slug)
	}
	list, err := ListPodcasts(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.Invalid != (p.Slug != "safe") {
			t.Fatal("alias group disposition incorrect")
		}
	}
}

func TestSessionContextsAndExpiry(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	path := "/podcasts/" + publicID(id) + "/pause"
	w := request(h, protectedRequest("GET", "/add", nil))
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("session cookie missing")
	}
	r := protectedRequest("GET", "/add", nil)
	r.AddCookie(cookies[0])
	token := g.sessionToken(r, netip.MustParseAddr("192.0.2.1"), time.Now())
	if token == "" || !strings.Contains(w.Body.String(), token) {
		t.Fatal("render token not bound to cookie")
	}
	a := testSession{cookies[0], token}
	b := sessionFor(t, g)
	if w := request(h, postRequest(path, testSession{a.cookie, b.token}, nil)); w.Code != 403 {
		t.Fatal("foreign session token accepted")
	}
	r = postRequest(path, a, nil)
	r.Header.Set("X-Forwarded-For", "192.0.2.2")
	if w := request(h, r); w.Code != 403 {
		t.Fatal("foreign client accepted")
	}
	expired, oldToken, err := g.newSession(netip.MustParseAddr("192.0.2.1"), time.Now().Add(-sessionTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, postRequest(path, testSession{expired, oldToken}, nil)); w.Code != 403 {
		t.Fatal("expired session accepted")
	}
	if w := request(h, postRequest(path, a, currentPauseForm(t, app.Roots.catalogue, id, nil))); w.Code != 303 {
		t.Fatal("valid session rejected")
	}
}

func TestHeadlessManagementUsesSameState(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	const old = "https://example.invalid/feed?token=synthetic-secret"
	const rotated = "https://rotated.invalid/feed?token=synthetic-new-secret"
	const body = `<rss><channel><title>Archive synthetic-secret</title><item><guid>synthetic-guid</guid><title>synthetic-guid</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, err := createCatalogueSubscriptionWithPrivacy(ctx, r, client, old, false)
	catMust(t, err)
	before, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	j, err := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, err)
	raw, err := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, err)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	v, err := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, err)
	if v.protected || v.hash != catalogueDigest(raw) {
		t.Fatal("original fixture did not qualify")
	}
	path := filepath.Join(media, v.folder, v.name)
	repairBytes(t, path, raw)
	stat, err := os.Stat(path)
	catMust(t, err)
	catMust(t, r.Close())

	// Exercise the actual offline JSON entry point with its exclusive root
	// lock, settings and recovery admission. Each command reopens the archive.
	archive := publicID(id)
	if _, err := localFixtureCommand(t, cfg, localRequest{Action: "rotate", Archive: archive, Locator: rotated}); !errors.Is(err, errSettings) {
		t.Fatal("unconfirmed rotation admitted", err)
	}
	for _, req := range []localRequest{
		{Action: "pause", Archive: archive},
		{Action: "filter-add", Archive: archive, Pattern: "synthetic-filter"},
		{Action: "date", Archive: archive, Date: "2025-01-01"},
		{Action: "rotate", Archive: archive, Locator: rotated, Confirm: true},
		{Action: "resume", Archive: archive},
		{Action: "list"},
		{Action: "show", Archive: archive},
	} {
		out, err := localFixtureCommand(t, cfg, req)
		catMust(t, err)
		for _, secret := range []string{"synthetic-secret", "synthetic-new-secret", "synthetic-guid", "synthetic-filter", "rotated.invalid"} {
			if bytes.Contains(out, []byte(secret)) {
				t.Fatal("ordinary local output leaks", req.Action)
			}
		}
		check := func(summary localSummary) {
			if summary.ID != archive || summary.Title != "Podcast" || summary.Recorded != 1 || summary.Paused || summary.FilterCount != 1 || summary.DownloadAfter == nil {
				t.Fatal("ordinary local summary is incorrect", req.Action)
			}
		}
		switch req.Action {
		case "list":
			var summaries []localSummary
			catMust(t, json.Unmarshal(out, &summaries))
			if len(summaries) != 1 {
				t.Fatal("local list did not enumerate the archive")
			}
			check(summaries[0])
		case "show":
			var summary localSummary
			catMust(t, json.Unmarshal(out, &summary))
			check(summary)
			if len(summary.Episodes) != 1 || summary.Episodes[0].Title != "Episode" {
				t.Fatal("local show did not retain the safely presented episode")
			}
		}
	}
	out, err := localFixtureCommand(t, cfg, localRequest{Action: "export"})
	if !errors.Is(err, errSettings) || len(out) != 0 {
		t.Fatal("unconfirmed export", err)
	}
	out, err = localFixtureCommand(t, cfg, localRequest{Action: "export", Confirm: true})
	catMust(t, err)
	if !bytes.Contains(out, []byte(rotated)) || bytes.Contains(out, []byte(old)) || bytes.Contains(out, []byte("synthetic-guid")) {
		t.Fatal("deliberate export did not preserve current source and hide historical evidence")
	}
	r, err = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer r.Close()
	m, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	if m.Paused || m.Generation != before.Generation+5 || m.SourceGeneration != before.SourceGeneration+1 || len(m.SkipPatterns) != 1 || m.SkipPatterns[0] != "synthetic-filter" || m.DownloadAfter == nil || m.DownloadAfter.Format("2006-01-02") != "2025-01-01" || m.FeedURL != rotated {
		t.Fatal("local state not durable")
	}
	after, err := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, err)
	if after.hash != v.hash || after.name != v.name || after.folder != v.folder || after.size != v.size {
		t.Fatal("headless settings changed archived identity")
	}
	repairBytes(t, path, raw)
	actual, err := os.Stat(path)
	catMust(t, err)
	if !os.SameFile(stat, actual) {
		t.Fatal("headless settings replaced archived bytes")
	}
}

func TestNearCapLegacyPressureAndAdmission(t *testing.T) {
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	dir := PodcastDir(root, "test")
	idx := &EpisodeIndex{}
	for i := 0; i < 240; i++ {
		idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: fmt.Sprintf("synthetic-%d", i), Title: "Recording", Description: strings.Repeat("d", 32<<10)})
	}
	data, err := encodeLegacyIndex(idx)
	if err != nil || len(data) < maxLegacyJSON*9/10 {
		t.Fatal("near-cap fixture not qualified", err)
	}
	if err := SaveIndex(dir, idx); err != nil {
		t.Fatal(err)
	}
	for range 32 {
		idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: "oversized", Description: strings.Repeat("x", 32<<10)})
	}
	if err := SaveIndex(dir, idx); err == nil {
		t.Fatal("oversized merged index persisted")
	}
	actual, err := os.ReadFile(filepath.Join(dir, indexFilename))
	if err != nil || !bytes.Equal(data, actual) {
		t.Fatal("oversize changed original")
	}
	var feed strings.Builder
	feed.WriteString(`<rss><channel><title>Archive</title>`)
	for i := range 240 {
		fmt.Fprintf(&feed, `<item><guid>synthetic-%d</guid><title>Recording</title><description>%s</description><enclosure url="https://example.invalid/%d.mp3" type="audio/mpeg"/></item>`, i, strings.Repeat("d", 32<<10), i)
	}
	feed.WriteString(`</channel></rss>`)
	app, id := nativeManagementApp(t, feed.String())
	g := testGate(t, app)
	h := g.middleware(app.routes())
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
		t.Fatal("auth preflight")
	}
	// Hold one real near-limit page admission while other authenticated routes
	// compete. Busy pages return promptly; static assets and control stay alive.
	entered, release := make(chan struct{}), make(chan struct{})
	busy := g.middleware(http.HandlerFunc(app.expensivePage(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release; app.catalogueHomePage(w, r) })))
	done := make(chan int, 1)
	go func() { done <- request(busy, protectedRequest("GET", "/", nil)).Code }()
	<-entered
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if w := request(h, protectedRequest("GET", "/", nil)); w.Code != 429 {
				t.Error("parallel expensive page admitted")
			}
		})
	}
	for _, path := range []string{"/healthz", "/static/style.css", "/podcasts/" + publicID(id) + "/cover.jpg"} {
		if w := request(h, protectedRequest("GET", path, nil)); w.Code != 200 {
			t.Fatal("lightweight route blocked")
		}
	}
	if w := request(h, postRequest("/podcasts/"+publicID(id)+"/pause", sessionFor(t, g), currentPauseForm(t, app.Roots.catalogue, id, nil))); w.Code != 303 {
		t.Fatal("control blocked by page")
	}
	wg.Wait()
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("near-cap page failed: %d", code)
	}
	ledger := &diskLedger{}
	space := func() (int64, int64, error) { return 8 << 30, 32 << 30, nil }
	free, err := ledger.reserve(space, 6<<30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.reserve(space, 8192); err == nil {
		t.Fatal("metadata reservation crossed floor")
	}
	free()
	free2, err := ledger.reserve(space, 8192)
	if err != nil {
		t.Fatal(err)
	}
	free2()
}

func fixtureCheckedClient(ctx context.Context, srv *httptest.Server) *checkedClient {
	c := newCheckedClient(ctx)
	tr := c.http.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	tr.DialContext = checkedDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{}
		conn, err := d.DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return fixturePeer{conn, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}}, nil
	})
	return c
}
func TestActualBodyIdleAndTotalDeadlines(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := fixtureCheckedClient(context.Background(), srv)
	for _, idle := range []bool{false, true} {
		req, _ := http.NewRequest("GET", "https://example.com/stall", nil)
		total := 100 * time.Millisecond
		if idle {
			total = time.Second
		}
		resp, err := c.do(req, total)
		if err != nil {
			t.Fatal("header failed", err)
		}
		if idle {
			resp.Body.(*boundedBody).idle = 50 * time.Millisecond
		}
		start := time.Now()
		_, err = readBounded(resp.Body, 1024)
		_ = resp.Body.Close()
		if err == nil || time.Since(start) > 800*time.Millisecond {
			t.Fatal("body deadline failed")
		}
	}
}
func TestActiveTransferCancellationPreservesIndex(t *testing.T) {
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	dir := PodcastDir(root, "test")
	gen := uint64(0)
	entered := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
	}))
	defer srv.Close()
	if err := SaveIndex(dir, &EpisodeIndex{Episodes: []EpisodeEntry{{GUID: "synthetic-id", IdentityKind: "guid", Title: "Recording", EnclosureURL: "https://example.com/media", ConfirmedGeneration: &gen}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := fixtureCheckedClient(ctx, srv)
	done := make(chan acquisitionResult, 1)
	go func() {
		done <- downloadOne(ctx, scopedClient(ctx, c, newPassBudget(root)), root, "test", newPassBudget(root))
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("transfer never entered")
	}
	cancel()
	select {
	case result := <-done:
		if result == successfulAcquisition {
			t.Fatal("cancelled transfer marked successful")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active transfer failed to join")
	}
	idx, err := LoadIndex(dir)
	if err != nil || idx.Episodes[0].Filename != "" {
		t.Fatal("cancelled transfer claimed")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.mp3"))
	if len(files) != 0 {
		t.Fatal("cancelled final published")
	}
}
func TestExportPreallocationBound(t *testing.T) {
	list := make([]PodcastMeta, maxOPMLFeeds)
	for i := range list {
		list[i] = PodcastMeta{Title: "Podcast", FeedURL: "https://example.invalid/?q=" + strings.Repeat("&", maxLocatorBytes-64)}
	}
	if _, err := ExportOPML(list); err == nil {
		t.Fatal("oversized escaped OPML accepted")
	}
}
func TestNativeTLSSessionAndForm(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	g.proxy = netip.Addr{}
	srv := httptest.NewTLSServer(g.middleware(app.routes()))
	defer srv.Close()
	get, _ := http.NewRequest("GET", srv.URL+"/add", nil)
	get.Host = g.host
	get.SetBasicAuth("test", "synthetic-password-long")
	resp, err := srv.Client().Do(get)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	cookies := resp.Cookies()
	if err != nil || resp.StatusCode != 200 || len(cookies) != 1 {
		t.Fatal("native TLS session failed")
	}
	r := httptest.NewRequest("GET", "https://podcairn.invalid/add", nil)
	r.AddCookie(cookies[0])
	token := g.sessionToken(r, netip.MustParseAddr("127.0.0.1"), time.Now())
	if token == "" || !bytes.Contains(body, []byte(token)) {
		t.Fatal("native token missing")
	}
	values := currentPauseForm(t, app.Roots.catalogue, id, url.Values{"csrf": {token}})
	post, _ := http.NewRequest("POST", srv.URL+"/podcasts/"+publicID(id)+"/pause", strings.NewReader(values.Encode()))
	post.Host = g.host
	post.SetBasicAuth("test", "synthetic-password-long")
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.Header.Set("Origin", g.origin)
	post.AddCookie(cookies[0])
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	result, err := client.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Body.Close()
	if result.StatusCode != 303 {
		t.Fatal("native TLS form rejected")
	}
}
