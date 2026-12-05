package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSimpleChaptersNative(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:psc="http://podlove.org/simple-chapters" xmlns:bad="https://example.invalid/other"><channel><title>Example</title><item><title>Episode</title><guid>psc-one</guid><description>Notes with synthetic-secret</description><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><psc:chapters version="1.2"><psc:chapter start="00:00:00.000" title="Opening" image="chapter.png" href="https://example.org/article"/><psc:chapter start="00:00:01.500" title="Conclusion" href="https://example.org/hidden?token=synthetic-secret"/><bad:chapter start="2" title="not a chapter"/></psc:chapters></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	var art bytes.Buffer
	catMust(t, png.Encode(&art, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/chapter.png":
			return syntheticResponse(req, art.Bytes(), "image/png"), nil
		default:
			t.Fatalf("unexpected fetch %s", req.URL.Path)
			return nil, nil
		}
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if done {
		t.Fatal("chapter artwork not acquired")
	}
	var body []byte
	var hash, id, key string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,body,sha256,recognition_key FROM companion_assets WHERE kind='chapters' AND state='retained'`).Scan(&id, &body, &hash, &key)
	}))
	if id == key || !validCompanionID(key) {
		t.Fatal("inline chapter identity is not opaque")
	}
	if catalogueDigest(body) != hash || !bytes.Contains(body, []byte("synthetic-secret")) || !bytes.Contains(body, []byte("00:00:01.500")) || !bytes.Contains(body, []byte("not a chapter")) {
		t.Fatal("inline declaration lost")
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || !bytes.Contains(b, []byte("/asset/"+id)) || !bytes.Contains(b, []byte(`<psc:chapter start="00:00:01.500" title="Conclusion"`)) || !bytes.Contains(b, []byte(`<psc:chapters version="1.2">`)) || bytes.Contains(b, []byte("synthetic-secret")) {
		t.Fatal("RSS declaration not safely delivered", code)
	}
	code, h, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
	if code != 200 || h.Get("Content-Type") != "application/json+chapters" {
		t.Fatal("chapter delivery", code)
	}
	var doc podcastChapters
	catMust(t, json.Unmarshal(b, &doc))
	if len(doc.Chapters) != 2 || doc.Chapters[0].Start != 0 || doc.Chapters[1].Start != 1.5 || doc.Chapters[0].Title != "Opening" || doc.Chapters[0].URL != "https://example.org/article" || doc.Chapters[1].URL != "" || !strings.Contains(doc.Chapters[0].Image, "/asset/") {
		t.Fatalf("wrong chapter view: %+v", doc)
	}
	u, e := url.Parse(doc.Chapters[0].Image)
	catMust(t, e)
	code, h, _ = g.exchange(t, "GET", u.Path, cred, nil, nil)
	if code != 200 || h.Get("Content-Type") != "image/jpeg" {
		t.Fatal("chapter artwork", code)
	}
	code, _, _ = g.exchange(t, "GET", u.Path, rssTestCredential{}, nil, nil)
	if code == 200 {
		t.Fatal("unauthenticated chapter artwork")
	}

	urlGrant := issueURLGrant(t, g, testPodcastID, "")
	assertURLFeedResources(t, g, testPodcastID, cred, urlGrant, 3)
	// An invalid timeline must not hide a private link from the classifier
	// or discard its explicitly declared artwork.
	malformed := strings.Replace(xml, "00:00:01.500", "invalid", 1)
	malformed = strings.ReplaceAll(malformed, "synthetic-secret", "synthetic-invalid-secret")
	malformed = strings.Replace(malformed, "chapter.png", "second.png", 1)
	next, e := ParseFeed([]byte(malformed))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), next))
	var pending int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE kind='chapter-art' AND state='pending'`).Scan(&pending)
	}))
	if pending != 1 {
		t.Fatal("malformed timeline lost artwork", pending)
	}
	code, _, b = g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || bytes.Contains(b, []byte("synthetic-invalid-secret")) {
		t.Fatal("malformed chapter exposed locator", code)
	}
}

func TestSimpleChapterTime(t *testing.T) {
	for _, c := range []struct {
		s string
		v float64
	}{{"0", 0}, {"1.5", 1.5}, {"00:01:02.500", 62.5}, {"90:00", 5400}} {
		if v, ok := simpleChapterTime(c.s); !ok || v != c.v {
			t.Fatal(c.s, v, ok)
		}
	}
	for _, s := range []string{"", "1e3", "-1", "NaN", "1::2", "0:60", "0:60:00", "1.", ".5", "1:2.5:3", "1:2:3:4"} {
		if _, ok := simpleChapterTime(s); ok {
			t.Fatal("invalid timestamp accepted", s)
		}
	}
}

func TestBothPublisherChapterForms(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00.500" title="Inline opening"/></psc:chapters><podcast:chapters url="https://example.invalid/chapters.json" type="application/json+chapters"/>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/chapters.json":
			return syntheticResponse(req, []byte(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Document opening"}]}`), "application/json+chapters"), nil
		default:
			t.Fatal("unexpected fetch")
			return nil, nil
		}
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var external string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT asset_id FROM companion_assets WHERE kind='chapters' AND mime!=? AND state='retained'", simpleChaptersMIME).Scan(&external)
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || bytes.Count(b, []byte("<podcast:chapters ")) != 1 || !bytes.Contains(b, []byte("/asset/"+external)) || !bytes.Contains(b, []byte(`<psc:chapter start="00:00:00.500" title="Inline opening"`)) {
		t.Fatal("publisher chapter forms collapsed or duplicated", code)
	}
	code, _, b = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+external, cred, nil, nil)
	if code != 200 || !bytes.Contains(b, []byte("Document opening")) {
		t.Fatal("external representation lost", code)
	}
}
