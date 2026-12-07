package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type fixtureHTTP func(*http.Request) (*http.Response, error)

func (f fixtureHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }
func (f fixtureHTTP) Get(s string) (*http.Response, error) {
	r, e := http.NewRequest("GET", s, nil)
	if e != nil {
		return nil, e
	}
	return f(r)
}
func TestCatalogueIngestQualifiedMP3(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-ingest", "A synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
	item.Enclosure.Length = fmt.Sprint(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": []string{"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	var name, finalHash, rawHash, phase string
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.raw_sha256,e.phase FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id`).Scan(&name, &finalHash, &rawHash, &phase)
	}))
	final, e := os.ReadFile(filepath.Join(media, "Example", name))
	catMust(t, e)
	if name != "2026-01-05-a-synthetic-episode.mp3" || phase != "archived" || rawHash != catalogueDigest(raw) || finalHash != catalogueDigest(final) || !bytes.Equal(raw, final) {
		t.Fatal("invalid recorded publication")
	}
	catalogueCount(t, r.catalogue, "intents", 0)
}
func TestCatalogueAdvisoryLengthIsNotTransportLength(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-ingest", "A synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
	item.Enclosure.Length = "1"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": []string{"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	var name, finalHash, rawHash, phase string
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.raw_sha256,e.phase FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id`).Scan(&name, &finalHash, &rawHash, &phase)
	}))
	final, e := os.ReadFile(filepath.Join(media, "Example", name))
	catMust(t, e)
	if phase != "archived" || rawHash != catalogueDigest(raw) || finalHash != catalogueDigest(final) || !bytes.Equal(raw, final) {
		t.Fatal("invalid recorded publication")
	}
	catalogueCount(t, r.catalogue, "intents", 0)
}
func TestCatalogueConditionalScopeTransport(t *testing.T) {
	t.Run("checked-refresh", func(t *testing.T) {
		ctx := t.Context()
		r, _, _ := syntheticArchive(t)
		const etag = `"synthetic-generation"`
		var requests, conditional atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			requests.Add(1)
			if req.Header.Get("If-None-Match") == etag {
				conditional.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = io.WriteString(w, `<rss><channel><title>Recording archive</title><item><guid>recording-one</guid><title>First recording</title><enclosure url="https://example.com/audio.mp3" type="audio/mpeg"/></item></channel></rss>`)
		}))
		defer srv.Close()
		client := fixtureCheckedClient(ctx, srv)
		id, err := createCatalogueSubscription(ctx, r, client, "https://example.com/feed")
		catMust(t, err)
		catMust(t, refreshCatalogue(ctx, r, client, id, nil))
		if requests.Load() != 2 || conditional.Load() != 1 {
			t.Fatalf("expected initial 200 and conditional 304, requests=%d conditional=%d", requests.Load(), conditional.Load())
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catalogueCount(t, r.catalogue, "accepted_items", 1)
	})
	t.Run("redirected-304", func(t *testing.T) {
		var redirected atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/feed" {
				if req.Header.Get("If-None-Match") != `"accepted"` {
					t.Error("initial scoped validator absent")
				}
				http.Redirect(w, req, "/other-feed", http.StatusFound)
				return
			}
			redirected.Add(1)
			if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
				t.Error("redirect leaked scoped validators")
			}
			w.WriteHeader(http.StatusNotModified)
		}))
		defer srv.Close()
		f, _, _, e := fetchScopedCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL, FeedValidators{ETag: `"accepted"`})
		if e == nil || f != nil || redirected.Load() != 1 {
			t.Fatal("redirected unsolicited 304 accepted or not exercised")
		}
	})
	sent := FeedValidators{ETag: "synthetic"}
	loc := "https://example.invalid/feed"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != "synthetic" {
			t.Fatal("validator absent")
		}
		return &http.Response{StatusCode: 304, Request: req, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})
	feed, effective, _, e := fetchScopedCatalogueSnapshot(client, loc, sent)
	catMust(t, e)
	if feed != nil || effective != loc {
		t.Fatal("304 scope")
	}
	redirected := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		r, _ := http.NewRequest("GET", "https://other.invalid/feed", nil)
		return &http.Response{StatusCode: 304, Request: r, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})
	if _, _, _, e = fetchScopedCatalogueSnapshot(redirected, loc, sent); e == nil {
		t.Fatal("redirected 304 accepted")
	}
}

// Same day and normalized title are not an identity. All path reservations
// remain independent of the episode ID and include unrelated occupants.
func TestCatalogueReadableFilenameCollisions(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	folder := filepath.Join(media, "Example")
	catMust(t, os.Mkdir(folder, 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	items := []RSSItem{
		sampleItem("distinct-alpha", "Same Title!", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/media/alpha"),
		sampleItem("distinct-beta", "Same Title", "Mon, 05 Jan 2026 01:00:00 GMT", "https://example.invalid/media/beta"),
		sampleItem("distinct-gamma", "Same Title?", "Mon, 05 Jan 2026 02:00:00 GMT", "https://example.invalid/media/gamma"),
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(items...)))
	// A case-folded, cross-extension physical occupant, a directory, and a
	// dangling symlink all block allocation before the first reservation.
	const base = "2026-01-05-same-title"
	foreign := filepath.Join(folder, "2026-01-05-SAME-TITLE.M4A")
	catMust(t, os.WriteFile(foreign, []byte("unrelated bytes"), 0640))
	catMust(t, os.Mkdir(filepath.Join(folder, base+"-2"), 0750))
	catMust(t, os.Symlink("missing-target", filepath.Join(folder, base+"-3.mp3")))
	// Absent physical names are still reserved by recorded claims.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		name := base + "-4.ogg"
		_, e := tx.Exec(`INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'unknown')`, testPodcastID, name, foldName(name), claimStem(name))
		return e
	}))
	client := nativeFixtureClient(raw)
	ids := map[string]bool{}
	for i := 5; i <= 7; i++ {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		if len(j.id) != 32 || ids[j.id] {
			t.Fatal("episode identity collision")
		}
		ids[j.id] = true
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
		want := fmt.Sprintf("%s-%d.mp3", base, i)
		var name, digest string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT exact_name,final_sha256 FROM path_claims p JOIN episodes e ON e.episode_id=p.episode_id WHERE e.episode_id=?`, j.id).Scan(&name, &digest)
		}))
		got, e := os.ReadFile(filepath.Join(folder, want))
		catMust(t, e)
		if name != want || catalogueDigest(got) != digest {
			t.Fatal("collision name or digest mismatch")
		}
		// Reopening the archive must not change the next allocation or old claims.
		if i == 5 {
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
		}
	}
	got, e := os.ReadFile(foreign)
	catMust(t, e)
	if string(got) != "unrelated bytes" {
		t.Fatal("foreign file changed")
	}
	if target, e := os.Readlink(filepath.Join(folder, base+"-3.mp3")); e != nil || target != "missing-target" {
		t.Fatal("symlink changed")
	}
	catalogueCount(t, r.catalogue, "path_claims", 4)
}

func TestCatalogueReadableFilenameManyUndatedCollisions(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	folder := filepath.Join(media, "Example")
	catMust(t, os.Mkdir(folder, 0750))
	j := catalogueJob{podcast: testPodcastID, folder: "Example", ep: EpisodeEntry{Title: "Repeated"}, meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true}}
	name, e := catalogueFilename(ctx, r, j)
	catMust(t, e)
	if name != "undated-repeated.mp3" {
		t.Fatal("unnecessary suffix")
	}
	catMust(t, os.WriteFile(filepath.Join(folder, name), nil, 0640))
	name, e = catalogueFilename(ctx, r, j)
	catMust(t, e)
	if name != "undated-repeated-2.mp3" {
		t.Fatal("first collision did not use suffix 2")
	}
	for i := 2; i <= 40; i++ {
		catMust(t, os.WriteFile(filepath.Join(folder, fmt.Sprintf("undated-repeated-%d.mp3", i)), nil, 0640))
	}
	name, e = catalogueFilename(ctx, r, j)
	catMust(t, e)
	if name != "undated-repeated-41.mp3" {
		t.Fatalf("unexpected collision name %q", name)
	}
	j.ep.Title = strings.Repeat("A", 500)
	name, e = catalogueFilename(ctx, r, j)
	catMust(t, e)
	if len(name) > 180 || name != "undated-"+strings.Repeat("a", 100)+".mp3" {
		t.Fatal("unbounded or unexpected long filename")
	}
}

func TestCataloguePreviouslyReservedFilenameRetained(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	name := "2026-01-05-episode-0-" + j.id + ".mp3"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,episode_id,reason) VALUES(?,?,?,?,?,'owned')`, j.podcast, name, foldName(name), claimStem(name), j.id)
		return e
	}))
	j, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if j.reserved != name {
		t.Fatal("reservation not retained")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	_, e = os.Stat(filepath.Join(media, j.folder, name))
	catMust(t, e)
	if _, e = os.Stat(filepath.Join(media, j.folder, "2026-01-05-episode-0.mp3")); !os.IsNotExist(e) {
		t.Fatal("old reservation was renamed")
	}
}
