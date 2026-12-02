package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"image"
	"image/color/palette"
	"image/gif"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRSSCachedNoteBodyIntegrity(t *testing.T) {
	ctx := context.Background()
	original := strings.Repeat("Original publisher notes for an ordinary episode. ", 800) + "End of the original note."
	r, _ := companionPendingFixture(t, "<description>"+original+"</description>")
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	if doc := g.feed(t, testPodcastID, cred, 1); doc.Channel.Items[0].Description != original {
		t.Fatal("positive control missing note")
	}
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT asset_id FROM companion_assets WHERE kind='notes'").Scan(&id)
	}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(strings.Repeat("x", len(original))), id)
		return e
	}))
	doc := g.feed(t, testPodcastID, cred, 1)
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
	t.Logf("after body-only corruption: RSS description=%q direct asset=%d", doc.Channel.Items[0].Description, code)
	if doc.Channel.Items[0].Description != "" || code != 404 {
		t.Error("RSS reused stale positive proof for corrupted BLOB")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(original), id)
		return e
	}))
	if doc := g.feed(t, testPodcastID, cred, 1); doc.Channel.Items[0].Description != original {
		t.Fatal("restored original note not advertised")
	}
}

func TestTranscriptHTTPRegisteredCharset(t *testing.T) {
	ctx := context.Background()
	for _, x := range []struct{ charset, text string }{{"WINDOWS-1251", "Привет, мир. Обычная запись.\n"}, {"ISO-8859-15", "Grüße, € und französisch: œ.\n"}} {
		t.Run(x.charset, func(t *testing.T) {
			raw := encodedTranscriptFixture(t, x.text, x.charset)
			// The fixture is independently encoded using iconv; independently decode it again.
			f := t.TempDir() + "/raw.txt"
			catMust(t, os.WriteFile(f, raw, 0600))
			if got := mediaTool(t, "iconv", "-f", x.charset, "-t", "UTF-8", f); !bytes.Equal(got, []byte(x.text)) {
				t.Fatal("independent encoding roundtrip failed")
			}
			r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
			_, e := acquireCompanion(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, raw, "text/plain; charset="+x.charset), nil
			}), testPodcastID, newPassBudget(media))
			var state string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT state FROM companion_assets WHERE kind='transcript'").Scan(&state)
			}))
			t.Logf("valid declared charset=%s retention=%s error=%v", x.charset, state, e)
			if e != nil || state != "retained" {
				t.Error("valid explicitly labelled transcript not archived")
			}
		})
	}
}

func TestTranscriptHTTPStructuredTypeWithoutCharset(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.vtt" type="application/octet-stream"/>`)
	raw := []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nOrdinary synthetic transcript.\n\n")
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		return syntheticResponse(req, raw, "text/vtt"), nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT asset_id FROM companion_assets WHERE kind='transcript' AND state='retained'").Scan(&id)
	}))
	body, typ, e := companionContent(ctx, r, testPodcastID, id, "https://example.invalid/archive")
	t.Logf("HTTP text/vtt, generic declaration: projection type=%q error=%v bytes=%d", typ, e, len(body))
	if e != nil || typ != "text/vtt" || !bytes.Equal(body, raw) {
		t.Error("explicit structured response type ignored without charset")
	}
}

// Synthetic two-frame GIF authored with Pillow; second frame deliberately truncated.
func TestCompanionGIFCompleteFrames(t *testing.T) {
	ctx := context.Background()
	raw, e := base64.StdEncoding.DecodeString("R0lGODlhQABAAIEAAP8AAAAAAAAAAAAAACH/C05FVFNDQVBFMi4wAwEAAAAh+QQAMgAAACwAAAAAQABAAAAIaQABCBxIsKDBgwgTKlzIsKHDhxAjSpxIsaLFixgzatzIsaPHjyBDihxJsqTJkyhTqlzJsqXLlzBjypxJs6bNmzhz6tzJs6fPn0CDCh1KtKjRo0iTKl3KtKnTp1CjSp1KtarVq1izagUQEAAh+QQBMgABACwAAAAAQABAAIEAAP8AAAAAAAAAAAAIaQABCBxIsKDBgwgTKlzIsKHDhxAjSpxIsaLFixgzatzIsaPHjyBDihxJsqTJkyhTqlzJsqXLlzBjypxJs6bNmzhz6tzJs6fPn0CDCh1KtKjRo0iTKl3KtKnTp1CjSp1KtarVq1izagUQEAA7")
	catMust(t, e)
	good, e := gif.DecodeAll(bytes.NewReader(raw))
	catMust(t, e)
	if len(good.Image) != 2 {
		t.Fatal("bad fixture")
	}
	cut := raw[:len(raw)-20]
	if _, e = gif.DecodeAll(bytes.NewReader(cut)); e == nil {
		t.Fatal("truncated GIF unexpectedly decoded completely")
	}
	for _, x := range []struct {
		name string
		body []byte
		want string
	}{{"complete", raw, "retained"}, {"truncated", cut, "pending"}} {
		t.Run(x.name, func(t *testing.T) {
			r, media := companionPendingFixture(t, `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.gif"/>`)
			_, e := acquireCompanion(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, x.body, "image/gif"), nil
			}), testPodcastID, newPassBudget(media))
			var state string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT state FROM companion_assets WHERE kind='artwork'").Scan(&state)
			}))
			t.Logf("GIF %s: state=%s error=%v", x.name, state, e)
			if state != x.want {
				t.Error("incomplete original treated as retained")
			}
		})
	}
}

func TestFileBackedGIFCompleteFrames(t *testing.T) {
	ctx := context.Background()
	g := &gif.GIF{}
	rng := rand.New(rand.NewSource(42))
	for range 3 {
		im := image.NewPaletted(image.Rect(0, 0, 2048, 2048), palette.Plan9)
		_, e := rng.Read(im.Pix)
		catMust(t, e)
		g.Image = append(g.Image, im)
		g.Delay = append(g.Delay, 10)
	}
	var encoded bytes.Buffer
	catMust(t, gif.EncodeAll(&encoded, g))
	raw := encoded.Bytes()
	if int64(len(raw)) <= maxCompanionBytes {
		t.Fatal("fixture not file-backed")
	}
	path := filepath.Join(t.TempDir(), "animation.gif")
	catMust(t, os.WriteFile(path, raw, 0600))
	mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-")
	for _, tc := range []struct {
		name string
		body []byte
		want int
	}{{"complete", raw, 1}, {"truncated", raw[:len(raw)-20], 0}} {
		t.Run(tc.name, func(t *testing.T) {
			r, media := companionPendingFixture(t, `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.gif"/>`)
			_, e := acquireCompanion(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, tc.body, "image/gif"), nil
			}), testPodcastID, newPassBudget(media))
			if tc.want == 1 {
				catMust(t, e)
			}
			catalogueCount(t, r.catalogue, "companion_files", tc.want)
			catalogueCount(t, r.catalogue, "companion_file_intents", 0)
			if tc.want == 1 {
				var id, hash string
				var size int64
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id`).Scan(&id, &hash, &size)
				}))
				if hash != catalogueDigest(raw) || size != int64(len(raw)) {
					t.Fatal("wrong original evidence")
				}
				repairBytes(t, filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id)), raw)
			}
		})
	}
}

// Exercise the actual authenticated delivery cache with same-size damage in
// each BLOB representation, not just inline notes or an isolated hash helper.
func TestRSSCachedCompanionBodyIntegrity(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:chapters url="https://example.invalid/chapters.json" type="application/json+chapters"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/><itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.gif"/>`)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	var art bytes.Buffer
	catMust(t, gif.Encode(&art, image.NewPaletted(image.Rect(0, 0, 8, 8), palette.Plan9), nil))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		case "/chapters.json":
			return syntheticResponse(req, []byte(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Introduction"}]}`), "application/json+chapters"), nil
		case "/transcript.txt":
			return syntheticResponse(req, []byte("Ordinary synthetic transcript"), "text/plain"), nil
		case "/art.gif":
			return syntheticResponse(req, art.Bytes(), "image/gif"), nil
		default:
			t.Fatalf("unexpected synthetic request: %s", req.URL.Path)
			return nil, nil
		}
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for range 3 {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("companion work missing")
		}
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	feed := func() []byte {
		t.Helper()
		code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if code != 200 {
			t.Fatal("feed", code)
		}
		return b
	}
	for _, kind := range []string{"chapters", "transcript", "artwork"} {
		t.Run(kind, func(t *testing.T) {
			var id string
			var original []byte
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT asset_id,body FROM companion_assets WHERE kind=? AND state='retained'", kind).Scan(&id, &original)
			}))
			route := "/archive/" + testPodcastID + "/asset/" + id
			if !bytes.Contains(feed(), []byte(route)) {
				t.Fatal("positive control missing")
			}
			code, _, _ := g.exchange(t, "GET", route, cred, nil, nil)
			if code != 200 {
				t.Fatal("asset positive control", code)
			}
			change := func(b []byte) {
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", b, id)
					return e
				}))
			}
			change(bytes.Repeat([]byte{'x'}, len(original)))
			if bytes.Contains(feed(), []byte(route)) {
				t.Fatal("stale cached proof")
			}
			code, _, _ = g.exchange(t, "GET", route, cred, nil, nil)
			if code != 404 {
				t.Fatal("damaged asset exposed", code)
			}
			change(original)
			if !bytes.Contains(feed(), []byte(route)) {
				t.Fatal("exact restoration not requalified")
			}
		})
	}
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code == 200 {
		t.Fatal("revoked grant retains access")
	}
}
