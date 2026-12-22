package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"html"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func noteTestPNG(t *testing.T, side int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, side, side))
	im.Set(1, 1, color.RGBA{uint8(side), 20, 30, 255})
	var b bytes.Buffer
	catMust(t, png.Encode(&b, im))
	return b.Bytes()
}

func TestNoteImageSelection(t *testing.T) {
	const base = "https://notes.example/shows/feed.xml"
	embedded := "data:image/png;base64," + base64.StdEncoding.EncodeToString(noteTestPNG(t, 4))
	for _, tc := range []struct{ name, note, base, want string }{
		{"absolute", `<p><img src="https://a.example/one.jpg" alt="x"></p>`, "", "https://a.example/one.jpg"},
		{"relative", `<img src="../art/one.jpg">`, base, "https://notes.example/art/one.jpg"},
		{"relative without a base", `<img src="one.jpg">`, "", ""},
		{"no scheme", `<img src="//a.example/one.jpg">`, base, "https://a.example/one.jpg"},
		{"plain address", `<img src="http://a.example/one.jpg">`, "", "http://a.example/one.jpg"},
		{"tracking pixel", `<img src="https://t.example/open.gif" width="1" height="1"/><img src="https://t.example/p" height="0px">`, "", ""},
		{"hidden", `<img src="https://t.example/open.gif" style="display:none">`, "", ""},
		{"script", `<img src="javascript:alert(1)"><img src="file:///etc/passwd"><img src="ftp://a.example/x">`, "", ""},
		{"local server", `<img src="https://127.0.0.1/x.png"><img src="https://user:pw@a.example/x.png">`, "", ""},
		{"two sources", `<img src="https://a.example/1.png" src="https://a.example/2.png">`, "", ""},
		{"malformed note", `<p><b>text</p></i><img alt="a > b" src='https://a.example/one.jpg?a=1&amp;b=2'>`, "", "https://a.example/one.jpg?a=1&b=2"},
		{"embedded", `<img src="` + embedded + `">`, "", embedded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			catMust(t, visitNoteImages(t.Context(), tc.note, tc.base, func(src string) error {
				if !slices.Contains(got, src) {
					got = append(got, src)
				}
				return nil
			}))
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("%.200q", got)
			}
		})
	}
}

func TestQualifiedNoteImagesCannotBeForged(t *testing.T) {
	digest := strings.Repeat("a", 64)
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	p := &passthroughMetadata{ctx: t.Context(), meta: &meta}
	forged := `&lt;img src="urn:podcairn:linked-image:` + digest + `" alt=""&gt;<img src="urn:podcairn:linked-image:` + digest + `" alt=""><a href="https://a.example/&quot;&gt;&lt;img src=x onerror=alert(1)&gt;">x</a><img src="https://a.example/x.png" onerror="alert(1)" alt="&quot;&gt;&lt;script&gt;alert(1)&lt;/script&gt;">`
	got, e := publisherNoteHTMLScoped(p, []byte(forged), "", true)
	catMust(t, e)
	linked := map[string]string{digest: "https://archive.example/asset/forged", catalogueDigest([]byte("https://a.example/x.png")): "https://archive.example/asset/real"}
	got = presentNoteImages(got, "https://archive.example", "note", linked)
	if strings.Contains(got, "asset/forged") || strings.Contains(got, "<script") || strings.Contains(got, "onerror=\"") || strings.Count(got, "<img ") != 1 || !strings.Contains(got, `<img src="https://archive.example/asset/real" alt="&#34;&gt;&lt;script&gt;`) {
		t.Fatal(got)
	}
	// Every other reader of the same note gets no picture and no placeholder.
	if got, e = publisherNoteHTML(p, []byte(`a<img src="https://a.example/x.png">b`)); e != nil || got != "ab" {
		t.Fatal(got, e)
	}
	if got := decodeEmbeddedImage("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg onload="alert(1)"/>`))); got != nil {
		t.Fatal("embedded markup accepted")
	}
}

// Linked and embedded pictures are archived, delivered as clean copies from
// this server, and do not make anything of the podcast private.
func TestNoteImagesInPrivateFeed(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	episode := readSemanticFixture(t, "media/plain.mp3")
	const linked, tracked, gone = "https://cdn.invalid/a8f3c9d1e5b7204f6a8c/picture.png", "https://cdn.invalid/open?user=1", "https://cdn.invalid/gone.png"
	embedded := "data:image/png;base64," + base64.StdEncoding.EncodeToString(noteTestPNG(t, 9))
	note := `<p>Before</p><p><a href="` + linked + `"><img src="` + linked + `" alt="A chart"></a></p><img src="` + tracked + `" width="1" height="1"><img src="` + gone + `"><img src="` + embedded + `" alt="Inside"><p>After a8f3c9d1e5b7204f6a8c</p>`
	raw := string(nativeTestFeed(1))
	raw = strings.Replace(raw, "<item>", `<description>`+html.EscapeString(`Show <img src="`+linked+`" alt="Logo">`)+`</description><item>`, 1)
	raw = strings.Replace(raw, "</item>", `<description>`+html.EscapeString(note)+`</description></item>`, 1)
	var requests []string
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Path == "/feed":
			return syntheticResponse(req, []byte(raw), "application/rss+xml"), nil
		case req.URL.Host == "media.invalid":
			return syntheticResponse(req, episode, "audio/mpeg"), nil
		}
		requests = append(requests, req.URL.String())
		resp := syntheticResponse(req, noteTestPNG(t, 7), "image/png")
		if req.URL.String() != linked {
			resp.StatusCode = http.StatusNotFound
		}
		return resp, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for range 8 {
		if done, _ := acquireCompanion(ctx, r, client, id, newPassBudget(media)); done {
			break
		}
	}
	slices.Sort(requests)
	if want := []string{linked, gone}; !slices.Equal(requests, want) {
		t.Fatalf("requests %q", requests)
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var role string
		if e := q.QueryRowContext(ctx, `SELECT role FROM private_locators WHERE podcast_id=? AND value=?`, id, linked).Scan(&role); e != nil && e != sql.ErrNoRows {
			return e
		}
		if role == locatorRoleLocator {
			t.Error("the address of a published picture became private")
		}
		a, e := readArchiveStatus(ctx, q, id, time.Now(), false)
		if a.CompanionPending != 0 || a.NoteImagesMissing != 1 {
			t.Errorf("status %+v", a)
		}
		return e
	}))
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	feed := html.UnescapeString(string(body))
	if code != 200 || strings.Count(feed, "<img ") != 3 || !strings.Contains(feed, `alt="A chart"`) || !strings.Contains(feed, `alt="Logo"`) || !strings.Contains(feed, "After a8f3c9d1e5b7204f6a8c") || strings.Contains(feed, "urn:podcairn:linked") || strings.Contains(feed, "data:") || strings.Contains(feed, tracked) || strings.Contains(feed, gone) {
		t.Fatalf("%d %.4000s", code, feed)
	}
	widths := map[int]int{}
	for _, m := range strings.Split(feed, `<img src="`)[1:] {
		address, _, _ := strings.Cut(m, `"`)
		_, path, ok := strings.Cut(address, g.server.URL)
		if !ok {
			t.Fatal("picture not served by the archive: ", address)
		}
		code, header, b := g.exchange(t, "GET", path, cred, nil, nil)
		im, kind, e := image.Decode(bytes.NewReader(b))
		if code != 200 || e != nil || kind != "jpeg" || header.Get("Content-Type") != "image/jpeg" {
			t.Fatal(path, code, kind, e)
		}
		widths[im.Bounds().Dx()]++
		if code, _, _ = g.exchange(t, "GET", path, rssTestCredential{}, nil, nil); code != http.StatusUnauthorized {
			t.Fatal("picture served without a credential: ", code)
		}
		if im.Bounds().Dx() == 9 {
			// Only a picture that this note shows has an address under it.
			for _, other := range []string{strings.Repeat("0", 64), catalogueDigest([]byte(linked))} {
				if code, _, _ = g.exchange(t, "GET", path[:len(path)-64]+other, cred, nil, nil); code != http.StatusNotFound {
					t.Fatal("unknown embedded picture: ", code)
				}
			}
		}
	}
	if widths[7] != 2 || widths[9] != 1 {
		t.Fatal(widths)
	}
	// A podcast app loads all pictures of a note at once.
	coverDecode.Lock()
	time.AfterFunc(50*time.Millisecond, coverDecode.Unlock)
	var wg sync.WaitGroup
	for range 3 {
		for _, m := range strings.Split(feed, `<img src="`)[1:] {
			address, _, _ := strings.Cut(m, `"`)
			_, path, _ := strings.Cut(address, g.server.URL)
			wg.Go(func() {
				if code, _, _ := g.exchange(t, "GET", path, cred, nil, nil); code != 200 {
					t.Error("parallel request: ", code)
				}
			})
		}
	}
	wg.Wait()
}

func TestNoteImageRetryGrows(t *testing.T) {
	r, _ := companionPendingFixture(t, `<description>&lt;img src="https://cdn.example/gone.png"&gt;</description>`)
	ctx := t.Context()
	now := time.Now()
	for _, tc := range []struct{ age, want time.Duration }{{time.Minute, time.Minute}, {30 * time.Hour, 30 * time.Hour}, {90 * 24 * time.Hour, noteImageMaxRetry}, {-time.Hour, 0}} {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			var id string
			if e := tx.QueryRowContext(ctx, `SELECT asset_id FROM companion_assets WHERE kind='note-image'`).Scan(&id); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `UPDATE companion_assets SET failed_at=?,failures=1,failure_state='retry' WHERE asset_id=?`, now.Add(-tc.age).UnixMilli(), id); e != nil {
				return e
			}
			got, e := noteImageRetryDelay(ctx, tx, id, now)
			if (got - tc.want).Abs() > time.Second {
				t.Errorf("after %s: %s", tc.age, got)
			}
			return e
		}))
	}
}

func TestRetainableImage(t *testing.T) {
	box := func(kind string, n int) string {
		return string([]byte{0, 0, byte((n + 8) >> 8), byte(n + 8)}) + kind + strings.Repeat("x", n)
	}
	avif := box("ftyp", 0)[:0] + "\x00\x00\x00\x14ftypavif\x00\x00\x00\x00mif1" + box("meta", 20) + box("mdat", 40)
	svg := `<?xml version="1.0"?><!DOCTYPE svg><svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`
	bmp := "BM\x40\x00\x00\x00" + strings.Repeat("\x00", 58)
	for _, tc := range []struct {
		name, data string
		want       bool
	}{{"avif", avif, true}, {"cut avif", avif[:len(avif)-1], false}, {"svg", svg, true}, {"cut svg", svg[:len(svg)-3], false}, {"bmp", bmp, true}, {"cut bmp", bmp[:60], false}, {"page", `<html><body>This picture is not available.</body></html>`, false}, {"text", strings.Repeat("not a picture ", 9), false}} {
		if got := retainableImage(context.Background(), strings.NewReader(tc.data), int64(len(tc.data))); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
