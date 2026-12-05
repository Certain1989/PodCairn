package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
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
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Example</title><description>Ordinary show description</description><item><title>Episode</title><guid>episode-one</guid><description>Ordinary notes with https://example.org/article</description><itunes:summary>Alternate ordinary summary</itunes:summary><content:encoded><p>Ordinary notes with <b>rich text</b>.</p><script>hidden script</script></content:encoded><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:chapters url="chapters.json" type="application/json+chapters"/><podcast:transcript url="https://assets.invalid/transcript.txt" type="application/json" language="en"/><podcast:transcript url="https://assets.invalid/transcript.html" type="text/html" language="en"/><itunes:image href="https://assets.invalid/episode.gif"/></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	scope := testCatalogueFeedScope(0)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feed))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	var im bytes.Buffer
	catMust(t, png.Encode(&im, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	var gifImage bytes.Buffer
	catMust(t, gif.Encode(&gifImage, image.NewPaletted(image.Rect(0, 0, 8, 8), color.Palette{color.Black, color.White}), nil))
	chapters := []byte(`{"version":"1.2.0","author":"Publisher","chapters":[{"startTime":0,"title":"Introduction","notes":"Opening notes","description":"Opening description","group":"Part One","speaker":"Presenter","skip":false,"tags":["History","Introduction"],"privateExtension":"https://tracking.example/resource","img":"https://assets.invalid/chapter.png"},{"startTime":1,"title":"Conclusion"}]}`)
	transcript := []byte(`{"version":"1.0.0","segments":[{"startTime":0,"endTime":1,"body":"Ordinary synthetic transcript","speaker":"Narrator"}],"opaque":"private unused field"}`)
	htmlTranscript := []byte("<!DOCTYPE html><html><head><title>Non-content title</title></head><body>" + strings.Repeat("<p>Ordinary transcript paragraph.</p>", 2000) + `<span hidden>Hidden marker A<b>Hidden child</b></span><div style="display:none">Hidden marker B</div><x:span xmlns:x="urn:synthetic">Hidden marker C</x:span><script>hidden script</script></body></html>`)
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
		case "episode.gif":
			return syntheticResponse(req, gifImage.Bytes(), "image/gif"), nil
		case "chapter.png":
			return syntheticResponse(req, im.Bytes(), "image/png"), nil
		case "transcript.html":
			return syntheticResponse(req, htmlTranscript, "text/html"), nil
		case "transcript.txt":
			if fail {
				res := syntheticResponse(req, []byte("Unavailable"), "text/plain")
				res.StatusCode = 404
				return res, nil
			}
			return syntheticResponse(req, transcript, "application/json"), nil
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
	var originalMarkup []byte
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT body FROM companion_assets WHERE kind='notes' AND mime='text/html'`).Scan(&originalMarkup)
	}))
	if string(originalMarkup) != `<p>Ordinary notes with <b>rich text</b>.</p><script>hidden script</script>` {
		t.Fatal("mixed XML note not retained")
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
	// Withdrawal from the current snapshot must not erase authority to
	// acquire a previously declared companion of an owned episode.
	withdrawn, e := ParseFeed([]byte(`<rss><channel><title>Example</title><description>Ordinary show description</description></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), withdrawn))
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
		rows, e := q.QueryContext(ctx, `SELECT asset_id,storage_kind,body,sha256 FROM companion_assets WHERE state='retained'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var b []byte
			var id, storage, h string
			if e = rows.Scan(&id, &storage, &b, &h); e != nil {
				return e
			}
			if storage == "file" {
				if b != nil {
					t.Fatal("duplicated file bytes in catalogue")
				}
				b = testCompanionOriginal(t, r, id)
			}
			if catalogueDigest(b) != h {
				t.Fatal("digest mismatch")
			}
			n++
		}
		if n != 9 {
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
	if !bytes.Contains(body, []byte("Ordinary notes")) || !bytes.Contains(body, []byte("rich text")) || bytes.Contains(body, []byte("hidden script")) || bytes.Contains(body, []byte("assets.invalid")) || bytes.Contains(body, []byte("chapters.json")) {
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
	if len(links) != 4 {
		t.Fatalf("asset references=%d: %s", len(links), body)
	}
	var htmlPath string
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
			for _, want := range []string{`"author":"Publisher"`, `"group":"Part One"`, `"speaker":"Presenter"`, `"skip":false`, `"tags":["History","Introduction"]`} {
				if !bytes.Contains(b, []byte(want)) {
					t.Fatalf("missing chapter metadata: %s", want)
				}
			}
			if bytes.Contains(b, []byte("tracking.example")) || bytes.Contains(b, []byte("privateExtension")) {
				t.Fatal("unknown external chapter extension exposed")
			}
			var doc podcastChapters
			catMust(t, json.Unmarshal(b, &doc))
			if len(doc.Chapters) != 2 || doc.Chapters[0].Image == "" || doc.Chapters[0].Notes != "Opening notes" || doc.Chapters[0].Description != "Opening description" {
				t.Fatal("chapter images absent")
			}
			u, e := url.Parse(doc.Chapters[0].Image)
			catMust(t, e)
			code, h, _ = g.exchange(t, "GET", u.Path, cred, nil, nil)
			if code != 200 || h.Get("Content-Type") != "image/jpeg" {
				t.Fatal("chapter image", code)
			}
		case "application/json":
			if !bytes.Contains(b, []byte("Ordinary synthetic transcript")) || bytes.Contains(b, []byte("opaque")) {
				t.Fatal("transcript changed")
			}
		case "text/plain; charset=utf-8":
			htmlPath = u.Path
			etag := h.Get("ETag")
			if etag != `"`+catalogueDigest(b)+`"` {
				t.Fatal("small HTML projection digest")
			}
			code, hdr, part := g.exchange(t, "GET", u.Path, cred, http.Header{"Range": {"bytes=10-40"}}, nil)
			if code != 206 || hdr.Get("ETag") != etag || !bytes.Equal(part, b[10:41]) {
				t.Fatal("small HTML projection range", code)
			}
			if code, _, empty := g.exchange(t, "GET", u.Path, cred, http.Header{"If-None-Match": {etag}}, nil); code != 304 || len(empty) != 0 {
				t.Fatal("small HTML conditional request", code)
			}
			if bytes.Count(b, []byte("Ordinary transcript paragraph.")) != 2000 || bytes.Contains(b, []byte("hidden script")) || bytes.Contains(b, []byte("Hidden marker")) || bytes.Contains(b, []byte("Hidden child")) || bytes.Contains(b, []byte("Non-content title")) || bytes.Contains(b, []byte("<p>")) {
				t.Fatal("HTML transcript lost or exposed unsafe markup")
			}
		case "image/jpeg":
		default:
			t.Fatal(h.Get("Content-Type"))
		}
	}
	urlGrant := issueURLGrant(t, g, testPodcastID, "")
	assertURLFeedResources(t, g, testPodcastID, cred, urlGrant, 5)
	if htmlPath == "" {
		t.Fatal("small HTML asset missing")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		original := testCompanionOriginal(t, r, filepath.Base(htmlPath))
		var hash string
		if e := q.QueryRowContext(ctx, `SELECT sha256 FROM companion_assets WHERE asset_id=? AND storage_kind='file'`, filepath.Base(htmlPath)).Scan(&hash); e != nil {
			return e
		}
		if !bytes.Equal(original, htmlTranscript) || hash != catalogueDigest(htmlTranscript) {
			t.Fatal("small HTML original changed")
		}
		return nil
	}))
	g.action(t, path, "revoke", cred.user, 303)
	if code, _, _ := g.exchange(t, "GET", htmlPath, cred, nil, nil); code != 401 {
		t.Fatal("revoked Basic grant admitted small HTML", code)
	}
	urlPath := rssURLPath(urlGrant, testPodcastID, "/asset/"+filepath.Base(htmlPath))
	if code, _, _ := fetchURLResource(t, g, urlPath, nil); code != 200 {
		t.Fatal("independent URL grant lost small HTML", code)
	}
	g.action(t, path, "revoke", urlGrant.id, 303)
	if code, _, _ := fetchURLResource(t, g, urlPath, nil); code != 401 {
		t.Fatal("revoked URL grant admitted small HTML", code)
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

func TestAlternateAudioFallbackNative(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		retry     bool
		malformed bool
		want      bool
		ambiguous bool
	}{
		{name: "not-found", status: 404, want: true}, {name: "broken-audio", status: 200, malformed: true, want: true}, {name: "auth", status: 401}, {name: "throttle", status: 429}, {name: "retry-after", status: 503, retry: true}, {name: "ambiguous", status: 404, ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			raw, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>episode-one</guid><enclosure url="https://example.invalid/primary.mp3" type="audio/mpeg"/><podcast:alternateEnclosure type="audio/mpeg"><podcast:source uri="alternate.mp3"/></podcast:alternateEnclosure>`
			if tc.ambiguous {
				xml += `<podcast:alternateEnclosure type="audio/mpeg"><podcast:source uri="other.mp3"/></podcast:alternateEnclosure>`
			}
			feed, e := ParseFeed([]byte(xml + `</item></channel></rss>`))
			catMust(t, e)
			scope := testCatalogueFeedScope(0)
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feed))
			primary, alt := 0, 0
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/primary.mp3":
					primary++
					res := syntheticResponse(req, []byte("not audio"), "audio/mpeg")
					res.StatusCode = tc.status
					if tc.retry {
						res.Header.Set("Retry-After", "120")
					}
					return res, nil
				case "/alternate.mp3":
					alt++
					return syntheticResponse(req, raw, "audio/mpeg"), nil
				default:
					t.Fatalf("unexpected fetch %s", req.URL.Path)
					return nil, nil
				}
			})
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			e = ingestCatalogueEpisode(ctx, r, client, j)
			if !tc.want {
				if e == nil || alt != 0 || primary != 1 {
					t.Fatalf("unexpected result %v, primary=%d alt=%d", e, primary, alt)
				}
				return
			}
			catMust(t, e)
			if primary != 1 || alt != 1 {
				t.Fatalf("wrong attempts %d %d", primary, alt)
			}
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var loc, actual string
				if e := q.QueryRowContext(ctx, `SELECT e.current_locator,a.locator FROM episodes e JOIN archived_alternate_sources a ON a.episode_id=e.episode_id WHERE e.episode_id=?`, j.id).Scan(&loc, &actual); e != nil {
					return e
				}
				if loc != "https://example.invalid/primary.mp3" || actual != "https://example.invalid/alternate.mp3" {
					t.Fatal("identity or provenance changed")
				}
				return nil
			}))
			catMust(t, os.Remove(filepath.Join(media, v.folder, v.name)))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
			if primary != 1 || alt != 2 {
				t.Fatalf("repair fetched wrong source %d %d", primary, alt)
			}
		})
	}
}

func TestLargePublisherNotesAcceptedSnapshot(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	description := strings.Repeat("Ordinary synthetic description. ", 1600)
	summary := strings.Repeat("Ordinary synthetic summary. ", 1800)
	encoded := strings.Repeat("<p>Ordinary synthetic detail.</p>", 1600)
	feed, e := ParseFeed([]byte(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Example</title><item><title>Episode</title><guid>large-notes</guid><description>` + description + `</description><itunes:summary>` + summary + `</itunes:summary><content:encoded><![CDATA[` + encoded + `]]></content:encoded><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var b []byte
		if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=?`, testPodcastID).Scan(&b); e != nil {
			return e
		}
		if len(b) <= maxPrivateObservation {
			t.Fatal("fixture did not exceed former limit")
		}
		var item RSSItem
		catMust(t, json.Unmarshal(b, &item))
		if item.Description != description || item.ITunesSummary != summary || item.ContentEncoded != encoded {
			t.Fatal("lost notes")
		}
		var retained int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE episode_id=? AND kind='notes' AND state='retained'`, j.id).Scan(&retained); e != nil {
			return e
		}
		if retained != 3 {
			t.Fatal("missing companion notes")
		}
		return nil
	}))
	_, _, e = loadUpstreamRepairJob(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
}

// A publisher can supply a recognizable chapter document whose timeline or
// extension fields are unusable. Retain the original and its explicitly
// declared artwork, but never advertise an invented timeline.
func TestExternalChapterRetentionWithoutTimeline(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>chapters</guid><description>Notes contain SyntheticChapterSecret</description><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:chapters url="https://assets.invalid/chapters.json" type="application/json+chapters"/></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	chapters := []byte(`{"version":"1.2.0","chapters":[{"startTime":"invalid","title":{"extension":"private"},"img":"chapter.png","url":"https://example.org/article?token=SyntheticChapterSecret"},{"title":"Missing start","img":"other.png"}]}`)
	var imageBytes bytes.Buffer
	catMust(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	seen := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("credential forwarded")
		}
		seen[req.URL.String()]++
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		case "/chapters.json":
			return syntheticResponse(req, chapters, "application/json+chapters"), nil
		case "/chapter.png", "/other.png":
			return syntheticResponse(req, imageBytes.Bytes(), "image/png"), nil
		default:
			t.Fatal("unexpected fetch")
			return nil, nil
		}
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for i := 0; i < 4; i++ {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			break
		}
	}
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var hash string
		if e := q.QueryRowContext(ctx, `SELECT asset_id,sha256 FROM companion_assets WHERE kind='chapters' AND state='retained' AND storage_kind='file'`).Scan(&id, &hash); e != nil {
			return e
		}
		if !bytes.Equal(testCompanionOriginal(t, r, id), chapters) || hash != catalogueDigest(chapters) {
			t.Fatal("chapter original lost")
		}
		var n int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_declarations d JOIN companion_assets a ON a.asset_id=d.current_id WHERE d.parent_id=? AND d.kind='chapter-art' AND a.state='retained' AND a.sha256=?`, id, catalogueDigest(imageBytes.Bytes())).Scan(&n); e != nil {
			return e
		}
		if n != 2 {
			t.Fatal("explicit artwork association missing", n)
		}
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE parent_id=? AND kind='chapter-art' AND state='retained'`, id).Scan(&n); e != nil {
			return e
		}
		if n != 1 {
			t.Fatal("identical artwork stored twice", n)
		}
		return nil
	}))
	if seen["https://assets.invalid/chapter.png"] != 1 || seen["https://assets.invalid/other.png"] != 1 || len(seen) != 4 {
		t.Fatal("wrong companion fetch set")
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || bytes.Contains(b, []byte("/asset/"+id)) || bytes.Contains(b, []byte("SyntheticChapterSecret")) {
		t.Fatal("invalid timeline or private text disclosed", code)
	}
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
	if code != 404 {
		t.Fatal("unqualified chapter served", code)
	}
	for _, invalid := range []string{`{"chapters":[{"title":"Missing"}]}`, `{"chapters":[{"startTime":null}]}`, `{"chapters":[{"startTime":0},{"startTime":0}]}`} {
		if _, e := parsePodcastChapters([]byte(invalid)); e == nil {
			t.Fatal("invalid chapter timestamps accepted")
		}
	}
	if _, e := parsePodcastChapters([]byte(`{"chapters":[{"startTime":0}]}`)); e != nil {
		t.Fatal("explicit zero timestamp rejected")
	}
	for _, invalid := range []string{`{"error":"not a chapter document"}`, `{"chapters":[null]}`, `{"chapters":[`} {
		if _, e := declaredChapterReferences([]byte(invalid)); e == nil {
			t.Fatal("non-chapter document accepted")
		}
	}
}
