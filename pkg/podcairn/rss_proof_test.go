package podcairn

import (
	"bytes"
	"context"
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
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	path := filepath.Join(t.TempDir(), "long.flac")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=sample_rate=48000:duration=120:seed=17", "-c:a", "flac", "-sample_fmt", "s16", "-compression_level", "0", path)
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
	var items []RSSItem
	for i := range 2 {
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
	g.action(t, "/distribution", "enable", "", 303)
	management := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, management, "enable", "", 303)
	cred := g.action(t, management, "create", "", 200)
	// Both normal and restricted original-file proofs may complete through
	// bounded workers. The initial normal feed must converge in full too.
	waitRSSComplete(t, g, testPodcastID, cred, len(items))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
	feedPath := "/archive/" + testPodcastID + "/feed.xml"
	deadline := time.Now().Add(20 * time.Second)
	incomplete := 0
	for {
		code, _, body := g.exchange(t, "GET", feedPath, cred, nil, nil)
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
		incomplete++
		time.Sleep(250 * time.Millisecond)
	}
	if incomplete == 0 {
		t.Fatal("long proof did not exercise independent progress")
	}
	for _, id := range ids {
		mediaPath := "/archive/" + testPodcastID + "/media/" + id
		code, _, _ := g.exchange(t, "HEAD", mediaPath, cred, nil, nil)
		if code != 200 {
			t.Fatal("HEAD", code)
		}
		code, _, body := g.exchange(t, "GET", mediaPath, cred, http.Header{"Range": {"bytes=0-63"}}, nil)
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
	code, _, _ := g.exchange(t, "HEAD", "/archive/"+testPodcastID+"/media/"+ids[0], cred, nil, nil)
	if code == 200 {
		t.Fatal("changed file reused proof")
	}
	g.feed(t, testPodcastID, cred, 1)
}

func waitRSSComplete(t *testing.T, g *rssTestGateway, podcast string, cred rssTestCredential, count int) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for {
		code, _, body := g.exchange(t, "GET", "/archive/"+podcast+"/feed.xml", cred, nil, nil)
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
	ctx := context.Background()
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
	g.action(t, "/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	p := "/archive/" + testPodcastID + "/media/" + j.id
	code, _, body := g.exchange(t, "GET", p, cred, nil, nil)
	if code != 200 || !bytes.Equal(body, raw) {
		t.Fatal("initial original unavailable", code)
	}
	// A later accepted publisher locator adds a known private credential to the
	// same context. Unchanged bytes and digest must not reuse an old proof.
	next := sampleItem("second", "Second", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/another.mp3?token="+secret)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item, next)))
	g.feed(t, testPodcastID, cred, 0)
	code, _, body = g.exchange(t, "GET", p, cred, nil, nil)
	if code != 404 || bytes.Contains(body, []byte(secret)) {
		t.Fatal("old proof reused", code)
	}
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
}
