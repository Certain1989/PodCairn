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
	"time"
)

func TestCompanionAssetsNative(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Example</title><description>Ordinary show description</description><item><title>Episode</title><guid>episode-one</guid><description>Ordinary notes with https://example.org/article</description><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:chapters url="chapters.json" type="application/json+chapters"/><podcast:transcript url="https://assets.invalid/transcript.txt" type="text/plain" language="en"/><itunes:image href="https://assets.invalid/episode.png"/></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	scope := testCatalogueFeedScope(0)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feed))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	var im bytes.Buffer
	catMust(t, png.Encode(&im, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	chapters := []byte(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Introduction","img":"https://assets.invalid/chapter.png"},{"startTime":1,"title":"Conclusion"}]}`)
	transcript := []byte("Ordinary synthetic transcript\nSecond line.")
	fail := true
	seen := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("credential forwarded")
		}
		seen[req.URL.String()]++
		switch filepath.Base(req.URL.Path) {
		case "audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "chapters.json":
			return syntheticResponse(req, chapters, "application/json+chapters"), nil
		case "episode.png", "chapter.png":
			return syntheticResponse(req, im.Bytes(), "image/png"), nil
		case "transcript.txt":
			if fail {
				res := syntheticResponse(req, []byte("Unavailable"), "text/plain")
				res.StatusCode = 503
				return res, nil
			}
			return syntheticResponse(req, transcript, "text/plain"), nil
		default:
			t.Fatalf("unexpected fetch %s", req.URL.Path)
			return nil, nil
		}
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("ordinary audio protected")
	}
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
	for i := 0; i < 8; i++ {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		if done {
			break
		}
		if e != nil && !fail {
			t.Fatal(e)
		}
	}
	var pending int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE state='pending'`).Scan(&pending)
	}))
	if pending != 1 {
		t.Fatalf("pending=%d", pending)
	}
	ids, e := dueCompanionPodcasts(ctx, r.catalogue, time.Now())
	catMust(t, e)
	if len(ids) != 0 {
		t.Fatal("backoff not honored")
	}
	fail = false
	ids, e = dueCompanionPodcasts(ctx, r.catalogue, time.Now().Add(time.Hour))
	catMust(t, e)
	if len(ids) != 1 {
		t.Fatal("independent retry not eligible")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET retry_at=0 WHERE state='pending'`)
		return e
	}))
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if done {
		t.Fatal("retry did not fetch")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT body,sha256 FROM companion_assets WHERE state='retained'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var b []byte
			var h string
			if e = rows.Scan(&b, &h); e != nil {
				return e
			}
			if catalogueDigest(b) != h {
				t.Fatal("digest mismatch")
			}
			n++
		}
		if n != 6 {
			t.Fatalf("retained=%d", n)
		}
		return rows.Err()
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatalf("feed %d %s", code, body)
	}
	if !bytes.Contains(body, []byte("Ordinary notes")) || bytes.Contains(body, []byte("assets.invalid")) || bytes.Contains(body, []byte("chapters.json")) {
		t.Fatalf("bad feed %s", body)
	}
	// The XML uses namespaced elements. Fetch their local references rather than
	// trusting the upstream declarations or leaking the original URL.
	var links []string
	for _, line := range strings.Split(string(body), `"`) {
		if strings.HasPrefix(line, g.server.URL+"/archive/") && strings.Contains(line, "/asset/") {
			links = append(links, line)
		}
	}
	if len(links) != 3 {
		t.Fatalf("asset references=%d: %s", len(links), body)
	}
	for _, link := range links {
		u, e := url.Parse(link)
		catMust(t, e)
		code, h, b := g.exchange(t, "GET", u.Path, cred, nil, nil)
		if code != 200 {
			t.Fatalf("asset %d", code)
		}
		denied, _, _ := g.exchange(t, "GET", u.Path, rssTestCredential{}, nil, nil)
		if denied == 200 {
			t.Fatal("unauthenticated asset")
		}
		switch h.Get("Content-Type") {
		case "application/json+chapters":
			var doc podcastChapters
			catMust(t, json.Unmarshal(b, &doc))
			if len(doc.Chapters) != 2 || doc.Chapters[0].Image == "" {
				t.Fatal("chapter images absent")
			}
			u, e := url.Parse(doc.Chapters[0].Image)
			catMust(t, e)
			code, h, _ = g.exchange(t, "GET", u.Path, cred, nil, nil)
			if code != 200 || h.Get("Content-Type") != "image/jpeg" {
				t.Fatal("chapter image", code)
			}
		case "text/plain; charset=utf-8":
			if !bytes.Equal(b, transcript) {
				t.Fatal("transcript changed")
			}
		case "image/jpeg":
		default:
			t.Fatal(h.Get("Content-Type"))
		}
	}
	for loc := range seen {
		if strings.Contains(loc, "example.org/article") {
			t.Fatal("description link crawled")
		}
	}
}

func TestUniqueAudioAlternateEnclosure(t *testing.T) {
	prefix := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>episode-one</guid>`
	suffix := `</item></channel></rss>`
	alternate := `<podcast:alternateEnclosure type="audio/wav"><podcast:source uri="audio.wav"/></podcast:alternateEnclosure>`
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := prefix + strings.ReplaceAll(alternate, "audio/wav", "audio/mpeg") + suffix
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, []byte(xml), "application/rss+xml"), nil
		}
		if req.URL.Path != "/audio.wav" {
			t.Fatal("wrong source")
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	feed, effective, _, e := fetchCatalogueSnapshot(client, "https://example.invalid/feed")
	catMust(t, e)
	if feed.Channel.Items[0].Enclosure.URL != "https://example.invalid/audio.wav" {
		t.Fatal("relative alternate missing")
	}
	scope := testCatalogueFeedScope(0)
	scope.effective = effective
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feed))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
	for _, tc := range []struct{ declarations, want string }{{alternate + strings.ReplaceAll(alternate, "audio.wav", "other.wav"), ""}, {alternate + `<enclosure url="https://example.invalid/primary.mp3" type="audio/mpeg"/>`, "https://example.invalid/primary.mp3"}} {
		f, e := ParseFeed([]byte(prefix + tc.declarations + suffix))
		catMust(t, e)
		if f.Channel.Items[0].Enclosure.URL != tc.want {
			t.Fatal("ambiguous or primary source selected incorrectly")
		}
	}
}
