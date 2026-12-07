package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResourceBudgetConfiguration(t *testing.T) {
	parse := func(env map[string]string) (resourceBudgets, error) {
		return loadResourceBudgets(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	}
	defaults := defaultResourceBudgets()
	got, err := parse(nil)
	if err != nil || got != defaults {
		t.Fatalf("default budget: %v %v", got, err)
	}
	low := map[string]string{
		"RSS_MAX_REQUESTS": "4", "RSS_MAX_STREAMS": "2", "RSS_MAX_LONG_ASSEMBLIES": "1", "RSS_PROOF_WORKERS": "1",
		"MANAGEMENT_MAX_REQUESTS": "4", "HTTP_MAX_CONNECTIONS": "16", "MANAGEMENT_HASH_WORKERS": "1",
	}
	high := map[string]string{
		"RSS_MAX_REQUESTS": "128", "RSS_MAX_STREAMS": "64", "RSS_MAX_LONG_ASSEMBLIES": "8", "RSS_PROOF_WORKERS": "8",
		"MANAGEMENT_MAX_REQUESTS": "64", "HTTP_MAX_CONNECTIONS": "512", "MANAGEMENT_HASH_WORKERS": "4",
	}
	lowExpected, highExpected := defaults, defaults
	lowExpected.RSSRequests, lowExpected.RSSStreams, lowExpected.RSSLongAssemblies, lowExpected.RSSProofWorkers = 4, 2, 1, 1
	lowExpected.ManagementRequests, lowExpected.HTTPConnections, lowExpected.ManagementHashWorkers = 4, 16, 1
	highExpected.RSSRequests, highExpected.RSSStreams, highExpected.RSSLongAssemblies, highExpected.RSSProofWorkers = 128, 64, 8, 8
	highExpected.ManagementRequests, highExpected.HTTPConnections, highExpected.ManagementHashWorkers = 64, 512, 4
	for _, tc := range []struct {
		name string
		env  map[string]string
		want resourceBudgets
	}{
		{"low", low, lowExpected},
		{"high", high, highExpected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, e := parse(tc.env)
			if e != nil || b != tc.want {
				t.Fatalf("effective budget: %v %v", b, e)
			}
			cfg := Config{ManagementMode: "external", AuthUser: "synthetic", PublicOrigin: "https://example.invalid", ListenAddr: "127.0.0.1:8080", TrustedProxyIP: "127.0.0.1", PollInterval: time.Hour, LogFormat: "json", budgets: b}
			gate, e := managementGate(cfg)
			catMust(t, e)
			if cap(gate.inflight) != b.ManagementRequests || cap(gate.hashSlots) != b.ManagementHashWorkers {
				t.Fatal("management budget not applied")
			}
			d := newRSSDeliveryWithBudgets(t.Context(), nil, cfg.PublicOrigin, b)
			defer d.stopAndWait()
			if cap(d.requests) != b.RSSRequests || cap(d.streams) != b.RSSStreams || cap(d.longFeeds) != b.RSSLongAssemblies || d.proofWorkerLimit != b.RSSProofWorkers {
				t.Fatal("RSS budget not applied")
			}
			// Portable configuration keeps its version and contains no source-machine capacities.
			id := "00000000000000000000000000000001"
			saved := settingsFile(cfg, id)
			cfg.budgets = defaults
			restored, e := checkedSettings(saved, cfg, id)
			catMust(t, e)
			if restored.budgets != defaults || saved.Version != archiveConfigVersion {
				t.Fatal("saved settings replaced destination capacity")
			}
			before, e := json.Marshal(saved)
			catMust(t, e)
			after, e := json.Marshal(settingsFile(restored, id))
			catMust(t, e)
			if string(before) != string(after) {
				t.Fatal("machine budget altered portable config")
			}
		})
	}
	for _, field := range defaults.fields() {
		for _, raw := range []string{"", "0", "-1", "18446744073709551616", "secret-synthetic-invalid"} {
			_, e := parse(map[string]string{field.name: raw})
			if e == nil || !strings.Contains(e.Error(), field.name) || strings.Contains(e.Error(), "secret-synthetic-invalid") {
				t.Fatalf("unsanitized or accepted invalid %s", field.name)
			}
		}
	}
	for _, env := range []map[string]string{
		{"RSS_MAX_REQUESTS": "18"}, {"HTTP_MAX_CONNECTIONS": "47"}, {"MANAGEMENT_MAX_REQUESTS": "1"}, {"ACQUISITION_PASS_MIB": "64"}, {"ACQUISITION_PASS_ATTEMPTS": "4"}, {"RSS_PARTIAL_CACHE_ENTRIES": "4", "RSS_PROOF_WORKERS": "8"},
	} {
		if _, e := parse(env); e == nil {
			t.Fatal("accepted incoherent budget", env)
		}
	}
}

func TestResourceBudgetInvalidStartup(t *testing.T) {
	for _, mode := range []string{"headless", "basic"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{ConfigDir: t.TempDir(), MediaDir: t.TempDir(), ManagementMode: mode, budgets: defaultResourceBudgets()}
			cfg.budgets.RSSStreams = -1
			e := RunWithInitialization(cfg)
			if e == nil || !strings.Contains(StartupDiagnostic(e), "resource budgets") {
				t.Fatal("invalid capacity not refused before startup", e)
			}
			for _, path := range []string{cfg.ConfigDir, cfg.MediaDir} {
				entries, e := os.ReadDir(path)
				catMust(t, e)
				if len(entries) != 0 {
					t.Fatal("invalid capacity mutated archive")
				}
			}
		})
	}
}

func TestResourceBudgetPassAndQueue(t *testing.T) {
	b := defaultResourceBudgets()
	b.PassMiB, b.PassAttempts, b.PollFeeds, b.EpisodeMiB, b.CompanionMiB, b.ArtworkKiB, b.FeedBytes, b.FeedItems, b.QueueJobs = 64, 4, 1, 16, 2, 64, 1<<20, 1000, 2
	_, e := b.checked()
	catMust(t, e)
	pass := newAcquisitionPassBudget("", b)
	for i := 0; i < b.PassAttempts; i++ {
		if !pass.attempt() {
			t.Fatal("premature attempt refusal")
		}
	}
	if pass.attempt() {
		t.Fatal("attempt capacity exceeded")
	}
	release, e := pass.reserveTransfer(63 << 20)
	catMust(t, e)
	if _, e = pass.reserveTransfer(2 << 20); !errors.Is(e, errBudget) {
		t.Fatal("transfer overcommitted", e)
	}
	release(1 << 20)
	release(0)
	done, e := pass.reserveTransfer(63 << 20)
	catMust(t, e)
	done(63 << 20)
	if _, e = pass.reserveTransfer(1); !errors.Is(e, errBudget) {
		t.Fatal("actual bytes not charged", e)
	}
	s := newScheduler(t.Context(), &App{budgets: b})
	jobs := []schedulerJob{{kind: "add", locator: "https://example.invalid/one"}, {kind: "add", locator: "https://example.invalid/two"}, {kind: "add", locator: "https://example.invalid/three"}}
	if _, e = s.enqueue(jobs); !errors.Is(e, errQueueBusy) || len(s.queue) != 0 {
		t.Fatal("oversized batch partially queued", e)
	}
	_, e = s.enqueue(jobs[:2])
	catMust(t, e)
	if _, e = s.enqueue(jobs[2:]); !errors.Is(e, errQueueBusy) {
		t.Fatal("queue capacity exceeded", e)
	}
	j, ok := s.pop()
	if !ok {
		t.Fatal("missing queued job")
	}
	s.finish(j, "done")
	_, e = s.enqueue(jobs[2:])
	catMust(t, e)
}

func TestResourceBudgetOPMLAndRSSCache(t *testing.T) {
	b := defaultResourceBudgets()
	b.OPMLFeeds = 201
	b.RSSRequests = 128
	b.RSSStreams = 64
	b.RSSRequestsPerSecond = 128
	b.HTTPConnections = 256
	b.RSSCacheEntries = 1024
	var raw strings.Builder
	raw.WriteString("<opml><body>")
	for i := 0; i < 201; i++ {
		fmt.Fprintf(&raw, `<outline xmlUrl="https://example.invalid/feed/%d"/>`, i)
	}
	raw.WriteString("</body></opml>")
	if _, e := ParseOPML(strings.NewReader(raw.String())); e == nil {
		t.Fatal("default OPML limit not applied")
	}
	urls, e := parseOPMLWithBudgets(strings.NewReader(raw.String()), b)
	catMust(t, e)
	if len(urls) != 201 {
		t.Fatal("OPML truncated")
	}
	d := newRSSDeliveryWithBudgets(t.Context(), nil, "https://example.invalid", b)
	defer d.stopAndWait()
	if cap(d.feeds) != b.RSSRequests-b.RSSStreams {
		t.Fatal("feed requests can occupy media capacity")
	}
	for i := 0; i < b.RSSRequests; i++ {
		if !d.limiter.admit(netip.MustParseAddr("192.0.2.1"), false) {
			t.Fatal("hidden old per-client burst limit", i)
		}
	}
	for i := 0; i < b.RSSCacheEntries+1; i++ {
		d.longHints.put(strconv.Itoa(i), true)
	}
	if _, ok := d.longHints.get("0"); ok || len(d.longHints.entries) != b.RSSCacheEntries {
		t.Fatal("cache limit not respected")
	}
}

// A real checked TLS request exercises both advertised and streaming lengths.
// A local policy refusal must leave a pending job, not an occupied path, a
// terminal hold or a partial accepted original.
func TestResourceBudgetIncomingEpisode(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	tone, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	raw := bytes.Repeat(tone, (1<<20)/len(tone)+1)
	var chunked atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/feed" {
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<rss><channel><title>Capacity fixture</title><item><guid>episode-one</guid><title>Episode one</title><enclosure url="https://example.com/audio.mp3" type="audio/mpeg"/></item></channel></rss>`)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		if chunked.Load() {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	c := fixtureCheckedClient(ctx, srv)
	c.budgets = defaultResourceBudgets()
	c.budgets.EpisodeMiB = 1
	id, e := createCatalogueSubscription(ctx, r, c, "https://example.com/feed")
	catMust(t, e)
	for _, chunk := range []bool{false, true} {
		chunked.Store(chunk)
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		pass := newAcquisitionPassBudget("", c.budgets)
		e = ingestCatalogueEpisode(ctx, r, scopedClient(ctx, c, pass), j)
		if !errors.Is(e, errObjectCapacity) {
			t.Fatalf("chunked=%v: %v", chunk, e)
		}
		if pass.transferReserved != 0 || pass.used > 1<<20+1 {
			t.Fatal("wire reservation leaked or exceeded")
		}
		catalogueCount(t, r.catalogue, "intents", 0)
		catalogueCount(t, r.catalogue, "path_claims", 0)
	}
	c.budgets.EpisodeMiB = 2
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, c, j))
	c.budgets.EpisodeMiB = 1
	var phase, hash string
	var size int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT phase,final_sha256,final_size FROM episodes WHERE episode_id=?", j.id).Scan(&phase, &hash, &size)
	}))
	if phase != "archived" || hash != catalogueDigest(raw) || size != int64(len(raw)) {
		t.Fatal("raised budget did not preserve original")
	}
	status, _, e := verifyCatalogueEpisode(ctx, r, id, j.id, maxEpisodeBytes)
	catMust(t, e)
	if status != "verified" {
		t.Fatal("lower budget invalidated original", status)
	}
}

// Empty accepted feeds are useful subscriptions, not malformed media. The
// blank artwork locator must never cause a request, claim or file.
func TestResourceBudgetEmptyArchive(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/feed" {
			t.Fatal("unexpected artwork fetch")
		}
		return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic empty archive</title></channel></rss>`), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://example.invalid/feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	done, e := acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	if !done {
		t.Fatal("blank cover not complete")
	}
	catalogueCount(t, r.catalogue, "artwork_evidence", 0)
	catalogueCount(t, r.catalogue, "path_claims", 0)
	if _, e = os.Lstat(filepath.Join(media, folder, coverFilename)); !os.IsNotExist(e) {
		t.Fatal("blank artwork created file", e)
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	doc := g.feed(t, id, cred, 0)
	if doc.Channel.Title != "Synthetic empty archive" {
		t.Fatal("empty feed title missing", doc.Channel.Title)
	}
}

func TestResourceBudgetFeedSlots(t *testing.T) {
	ctx := t.Context()
	c := newCatalogueCheckedClientWithBudgets(ctx, nil, defaultResourceBudgets())
	release, e := c.reserveFeed()
	catMust(t, e)
	if _, e = c.reserveFeed(); !errors.Is(e, errWriterBusy) {
		t.Fatal("input admission not bounded", e)
	}
	release()
	release2, e := c.reserveFeed()
	catMust(t, e)
	release2()

	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<rss><channel><title>Synthetic</title></channel></rss>`)
	}))
	defer srv.Close()
	client := fixtureCheckedClient(ctx, srv)
	client.budgets = defaultResourceBudgets()
	client.feedSlots = make(chan struct{}, 1)
	feed, _, _, e := fetchCatalogueSnapshot(client, checkedFeedFixtureURL)
	defer feed.releaseCapacity()
	catMust(t, e)
	if other, _, _, e := fetchCatalogueSnapshot(client, checkedFeedFixtureURL); other != nil || !errors.Is(e, errWriterBusy) || requests.Load() != 1 {
		t.Fatal("outstanding accepted input did not reserve the slot", e)
	}
	feed.releaseCapacity()
	feed.releaseCapacity()
	next, _, _, e := fetchCatalogueSnapshot(client, checkedFeedFixtureURL)
	defer next.releaseCapacity()
	catMust(t, e)
	if requests.Load() != 2 || len(client.feedSlots) != 1 {
		t.Fatal("input admission did not recover")
	}
	next.releaseCapacity()
	if len(client.feedSlots) != 0 {
		t.Fatal("feed slot leaked after use")
	}
}

func TestResourceBudgetAncillaryAcquisition(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	// Deterministic incompressible pixels produce a real PNG beyond 64 KiB.
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	rng := rand.New(rand.NewPCG(123, 456))
	for i := 0; i < len(img.Pix); i += 4 {
		x := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(x), byte(x>>8), byte(x>>16), 255
	}
	var picture bytes.Buffer
	catMust(t, png.Encode(&picture, img))
	if picture.Len() <= 64<<10 || picture.Len() > 512<<10 {
		t.Fatal("invalid artwork fixture size")
	}
	transcript := bytes.Repeat([]byte("Ordinary synthetic transcript text.\n"), 40000)
	if len(transcript) <= 1<<20 || len(transcript) > 2<<20 {
		t.Fatal("invalid transcript fixture size")
	}
	var chunked atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var raw []byte
		switch req.URL.Path {
		case "/feed":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Synthetic archive</title><image><url>https://example.com/cover.png</url></image><item><guid>episode-one</guid><title>Episode one</title><enclosure url="https://example.com/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.com/transcript.txt" type="text/plain"/></item></channel></rss>`)
			return
		case "/cover.png":
			w.Header().Set("Content-Type", "image/png")
			raw = picture.Bytes()
		case "/transcript.txt":
			w.Header().Set("Content-Type", "text/plain")
			raw = transcript
		default:
			t.Error("unexpected acquisition path")
			http.NotFound(w, req)
			return
		}
		if chunked.Load() {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	c := fixtureCheckedClient(ctx, srv)
	c.budgets = defaultResourceBudgets()
	c.budgets.ArtworkKiB, c.budgets.CompanionMiB = 64, 1
	id, e := createCatalogueSubscription(ctx, r, c, "https://example.com/feed")
	catMust(t, e)
	// The feed's own artwork declaration can also appear in companion work.
	// Make the transcript the only due companion for this isolated fixture.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=? WHERE kind!='transcript' AND state='pending'`, time.Now().Add(time.Hour).UnixMilli())
		return e
	}))
	for _, chunk := range []bool{false, true} {
		chunked.Store(chunk)
		pass := newAcquisitionPassBudget(media, c.budgets)
		_, e = acquireCatalogueCover(ctx, r, scopedClient(ctx, c, pass), id, pass)
		if !errors.Is(e, errObjectCapacity) {
			t.Fatalf("artwork chunked=%v: %v", chunk, e)
		}
		catalogueCount(t, r.catalogue, "artwork_evidence", 0)
		catalogueCount(t, r.catalogue, "path_claims", 0)
		_, e = acquireCompanion(ctx, r, scopedClient(ctx, c, pass), id, pass)
		if !errors.Is(e, errObjectCapacity) {
			t.Fatalf("companion chunked=%v: %v", chunk, e)
		}
		catalogueCount(t, r.catalogue, "companion_file_intents", 0)
		if pass.transferReserved != 0 {
			t.Fatal("reservation leaked")
		}
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=0 WHERE kind='transcript' AND state='pending'`)
			return e
		}))
	}
	c.budgets.ArtworkKiB, c.budgets.CompanionMiB = 512, 2
	pass := newAcquisitionPassBudget(media, c.budgets)
	done, e := acquireCatalogueCover(ctx, r, scopedClient(ctx, c, pass), id, pass)
	catMust(t, e)
	if !done {
		t.Fatal("raised artwork capacity did not advance")
	}
	_, e = acquireCompanion(ctx, r, scopedClient(ctx, c, pass), id, pass)
	catMust(t, e)
	var asset, hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,sha256 FROM companion_assets WHERE kind='transcript' AND state='retained'`).Scan(&asset, &hash)
	}))
	original, e := os.ReadFile(filepath.Join(media, archivePrivate, protectedFolder(id), companionFilename(asset)))
	catMust(t, e)
	if hash != catalogueDigest(transcript) || !bytes.Equal(original, transcript) {
		t.Fatal("raised companion capacity lost original")
	}
	c.budgets.ArtworkKiB, c.budgets.CompanionMiB = 64, 1
	status, _, e := verifyOwnedCoverLocked(ctx, r, id, maxCoverBytes, false)
	catMust(t, e)
	if status != "verified" {
		t.Fatal("lower input budget invalidated cover")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
