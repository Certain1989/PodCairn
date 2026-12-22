package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/xml"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRSSLongGenericProofProgress(t *testing.T) {
	runRSSLongProof(t, 120, 2, 25*time.Second)
}

// Opt-in stress qualification reproduces the original long aggregate rather
// than imposing multiple gigabytes of disk/CPU work on every race shard.
func TestRSSLargeAggregateProofProgress(t *testing.T) {
	if os.Getenv("PODCAIRN_RSS_LARGE_STRESS") != "1" {
		t.Skip("opt-in 24 long episode stress")
	}
	runRSSLongProof(t, 1200, 24, 5*time.Minute)
}

// clearFileStamps removes the durable file evidence, as for an expensive file that
// changed state since it was archived.
func clearFileStamps(t *testing.T, r *archiveRoots) {
	t.Helper()
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET final_stamp=NULL,final_scan=NULL`)
		return e
	}))
}

func longProofFixture(t *testing.T, duration int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "long.flac")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=sample_rate=48000:duration=%d:seed=17", duration), "-c:a", "flac", "-sample_fmt", "s16", "-compression_level", "0", path)
	raw, e := os.ReadFile(path)
	catMust(t, e)
	// Strip encoder metadata for the context-independent control, leaving the
	// independently encoded STREAMINFO and audio frames unchanged.
	if len(raw) < 42 || string(raw[:4]) != "fLaC" || raw[4]&127 != 0 {
		t.Fatal("bad fixture")
	}
	end := 4
	for {
		if end+4 > len(raw) {
			t.Fatal("bad metadata")
		}
		last := raw[end]&128 != 0
		n := int(raw[end+1])<<16 | int(raw[end+2])<<8 | int(raw[end+3])
		end += 4 + n
		if last {
			break
		}
	}
	if end > len(raw) {
		t.Fatal("bad metadata length")
	}
	raw = append(bytes.Clone(raw[:42]), raw[end:]...)
	raw[4] |= 128
	if len(raw) <= rssInlineProofBytes {
		t.Fatal("fixture too small", len(raw))
	}
	return raw
}

func runRSSLongProof(t *testing.T, duration, count int, wait time.Duration) {
	t.Helper()
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw := longProofFixture(t, duration)
	t.Logf("long proof workload: %d episodes, %d bytes each, %d total bytes", count, len(raw), int64(count)*int64(len(raw)))
	var items []RSSItem
	for i := range count {
		item := sampleItem(fmt.Sprintf("long-%d", i), fmt.Sprintf("Long synthetic episode %d", i), "Mon, 05 Jan 2026 00:00:00 GMT", fmt.Sprintf("https://example.invalid/audio/%d.flac", i))
		item.Enclosure.Type = "audio/flac"
		item.Enclosure.Length = fmt.Sprint(len(raw))
		items = append(items, item)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(items...)))
	var ids []string
	for range items {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		ids = append(ids, j.id)
		catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil }), j))
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	management := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, management, "enable", "", 303)
	cred := g.action(t, management, "create", "", 200)
	clearFileStamps(t, r)
	// Exercise independent worker progress on the cold, below-threshold
	// archive without durable evidence. One request may complete it by moving
	// to the long slot, so give it the whole convergence budget.
	feedPath := "/archive/" + testPodcastID + "/feed.xml"
	code, _, _ := rssProofExchangeWithin(t, g, "GET", feedPath, cred, nil, wait)
	if code != 200 && code != 503 {
		t.Fatalf("cold proof did not exercise independent progress: %d", code)
	}
	waitRSSComplete(t, g, testPodcastID, cred, len(items), wait)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
	// The context changed, so proofs must be established again. A retained
	// admission hint can now make the first response complete; do not require
	// an unnecessary failure to prove that the context was requalified.
	deadline := time.Now().Add(wait)
	for {
		code, _, body := rssProofExchangeWithin(t, g, "GET", feedPath, cred, nil, time.Until(deadline))
		if code == 200 {
			var doc rssDocument
			catMust(t, xml.Unmarshal(body, &doc))
			if len(doc.Channel.Items) != len(items) {
				t.Fatal("incomplete feed was published")
			}
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatalf("proof did not converge: %d", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, id := range ids {
		mediaPath := "/archive/" + testPodcastID + "/media/" + id
		code, _, _ := rssProofExchange(t, g, "HEAD", mediaPath, cred, nil)
		if code != 200 {
			t.Fatal("HEAD", code)
		}
		code, _, body := rssProofExchange(t, g, "GET", mediaPath, cred, http.Header{"Range": {"bytes=0-63"}})
		if code != 206 || !bytes.Equal(body, raw[:64]) {
			t.Fatal("range", code)
		}
	}
	// A same-size edit must not reuse either digest or proof evidence.
	var name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, ids[0]).Scan(&name)
	}))
	damaged := bytes.Clone(raw)
	damaged[len(damaged)-1] ^= 1
	catMust(t, os.WriteFile(filepath.Join(media, "Example", name), damaged, 0640))
	code, _, _ = rssProofExchange(t, g, "HEAD", "/archive/"+testPodcastID+"/media/"+ids[0], cred, nil)
	if code == 200 {
		t.Fatal("changed file reused proof")
	}
	waitRSSComplete(t, g, testPodcastID, cred, count-1, wait)
}

// Respect the service's existing admission limit rather than bypassing it
// for a large qualification workload. No other error is retried here.
func rssProofExchange(t *testing.T, g *rssTestGateway, method, path string, cred rssTestCredential, headers http.Header) (int, http.Header, []byte) {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		code, response, body := g.exchange(t, method, path, cred, headers, nil)
		if code != 429 {
			return code, response, body
		}
		if response.Get("Retry-After") != "1" {
			t.Fatal("missing admission retry hint")
		}
		time.Sleep(time.Second)
	}
	t.Fatal("admission did not recover")
	return 0, nil, nil
}

// A stress request admitted to the long slot may assemble in one request.
// Keep the existing convergence budget, including admission retries.
func rssProofExchangeWithin(t *testing.T, g *rssTestGateway, method, path string, cred rssTestCredential, headers http.Header, wait time.Duration) (int, http.Header, []byte) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for attempt := 0; attempt < 5; attempt++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("qualification request budget exhausted")
		}
		code, response, body := g.exchangeWithin(t, method, path, cred, headers, nil, remaining)
		if code != 429 {
			return code, response, body
		}
		if response.Get("Retry-After") != "1" {
			t.Fatal("missing admission retry hint")
		}
		time.Sleep(time.Second)
	}
	t.Fatal("admission did not recover")
	return 0, nil, nil
}

func waitRSSComplete(t *testing.T, g *rssTestGateway, podcast string, cred rssTestCredential, count int, waits ...time.Duration) {
	t.Helper()
	wait := 25 * time.Second
	if len(waits) > 0 {
		wait = waits[0]
	}
	deadline := time.Now().Add(wait)
	for {
		code, _, body := rssProofExchangeWithin(t, g, "GET", "/archive/"+podcast+"/feed.xml", cred, nil, time.Until(deadline))
		if code == 200 {
			var doc rssDocument
			catMust(t, xml.Unmarshal(body, &doc))
			if len(doc.Channel.Items) != count {
				t.Fatalf("feed count %d want %d", len(doc.Channel.Items), count)
			}
			return
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatalf("feed did not converge %d", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestRSSOriginalProofContextChanges(t *testing.T) {
	testRSSOriginalProofContextChanges(t, false)
}

func TestRSSDisputedOriginalProofContextChanges(t *testing.T) {
	testRSSOriginalProofContextChanges(t, true)
}

func testRSSOriginalProofContextChanges(t *testing.T, disputed bool) {
	t.Helper()
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	name := filepath.Join(t.TempDir(), "note.mp3")
	const secret = "SyntheticLaterLocatorSecret"
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "libmp3lame", "-metadata", "title="+secret, name)
	raw, e := os.ReadFile(name)
	catMust(t, e)
	item := sampleItem("original", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	p := "/archive/" + testPodcastID + "/media/" + j.id
	code, _, body := g.exchange(t, "GET", p, cred, nil, nil)
	if code != 200 || !bytes.Equal(body, raw) {
		t.Fatal("initial original unavailable", code)
	}
	if disputed {
		item.PubDate = "Tue, 06 Jan 2026 00:00:00 GMT"
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item)))
		g.feed(t, testPodcastID, cred, 1)
		code, _, body = g.exchange(t, "GET", p, cred, nil, nil)
		if code != 200 || !bytes.Equal(body, raw) {
			t.Fatal("publisher contradiction hid qualified original", code)
		}
	}
	// A later accepted publisher locator adds a known private credential to the
	// same context. Unchanged bytes and digest must not reuse an old proof.
	next := sampleItem("second", "Second", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/another.mp3?token="+secret)
	meta, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(meta.Generation)), feedWith(item, next)))
	g.feed(t, testPodcastID, cred, 0)
	code, _, body = g.exchange(t, "GET", p, cred, nil, nil)
	if code != 404 || bytes.Contains(body, []byte(secret)) {
		t.Fatal("old proof reused", code)
	}
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
}

// A count-selected feed can genuinely need more than the ordinary proof
// class. Do not send a partial XML document while the long pool is full;
// once a slot is available, bounded proof convergence must still work.
func TestRSSCountSelectedExpensiveProof(t *testing.T) {
	const count = rssLargeEpisodeThreshold + 1
	raw := longProofFixture(t, 120)
	r, _ := rssScaleArchive(t, count, 0)
	ctx := t.Context()
	item := sampleItem("additional-long", "Long synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/long.flac")
	item.Enclosure.Type = "audio/flac"
	item.Enclosure.Length = fmt.Sprint(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, raw, "audio/flac"), nil
	}), j))
	clearFileStamps(t, r)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	management := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, management, "enable", "", 303)
	cred := g.action(t, management, "create", "", 200)
	feed := "/archive/" + testPodcastID + "/feed.xml"
	var rivals []func()
	for i := 0; i < cap(g.delivery.longFeeds); i++ {
		_, finish, ok := g.delivery.beginLongAssembly(ctx, fmt.Sprintf("other-synthetic-archive-%d", i), func() {})
		if !ok {
			t.Fatal("rival slot unavailable", i)
		}
		defer finish()
		rivals = append(rivals, finish)
	}
	code, _, body := g.exchange(t, "GET", feed, cred, nil, nil)
	if code != 503 || bytes.Contains(body, []byte("<rss")) || !g.delivery.prefersLongFeed(testPodcastID) {
		t.Fatal("cold expensive fallback did not preserve complete-proof admission", code)
	}
	rivals[0]()
	waitRSSComplete(t, g, testPodcastID, cred, count+1, 25*time.Second)
}
