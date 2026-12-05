package podcairn

// Native media and companion presentation regression tests using synthetic sources.
import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestIndependentAdditionalAudio(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		args       []string
	}{
		{"tagged.aac", "audio/aac", []string{"-c:a", "aac", "-f", "adts", "-write_id3v2", "1", "-metadata", "title=Synthetic chapter example"}},
		{"lossless.caf", "audio/x-caf", []string{"-c:a", "alac", "-f", "caf"}},
		{"latm.loas", "audio/aac", []string{"-c:a", "aac", "-f", "latm"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			dir := t.TempDir()
			input := filepath.Join(dir, tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2"}, tc.args...)
			mediaTool(t, "ffmpeg", append(args, input)...)
			raw, e := os.ReadFile(input)
			catMust(t, e)
			item := sampleItem("variant", "Ordinary variant", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			item.Enclosure.Length = strconv.Itoa(len(raw))
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			// Independently encoded media must reject a truncated final frame/chunk.
			trunc, e := os.CreateTemp(dir, "truncated-")
			catMust(t, e)
			_, e = trunc.Write(raw[:len(raw)-1])
			catMust(t, e)
			if _, e = inspectCatalogueMedia(ctx, trunc, int64(len(raw)-1), mediaGeneric, j); e == nil {
				t.Fatal("truncated container qualified")
			}
			catMust(t, trunc.Close())
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			decodedPCM(t, input)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary variant protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("decoded PCM changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(raw, delivered) {
				t.Fatalf("RSS publication: %d", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}

func independentArt(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			im.Set(x, y, c)
		}
	}
	var out bytes.Buffer
	catMust(t, png.Encode(&out, im))
	return out.Bytes()
}

func TestIndependentInlineChapterImageCache(t *testing.T) {
	for _, warmWithImage := range []bool{false, true} {
		t.Run(fmt.Sprint(warmWithImage), func(t *testing.T) {
			ctx := context.Background()
			r, media := companionPendingFixture(t, `<psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00.500" title="Inline opening" image="chapter.png"/></psc:chapters>`)
			raw, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			art := independentArt(t, color.RGBA{R: 255, A: 255})
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/audio.mp3" {
					return syntheticResponse(req, raw, "audio/mpeg"), nil
				}
				if req.URL.Path == "/chapter.png" {
					return syntheticResponse(req, art, "image/png"), nil
				}
				t.Fatalf("unexpected fetch %s", req.URL.Path)
				return nil, nil
			})
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			acquire := func() string {
				_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
				catMust(t, e)
				var id string
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, "SELECT asset_id FROM companion_assets WHERE kind='chapter-art' AND state='retained'").Scan(&id)
				}))
				return id
			}
			var id string
			if warmWithImage {
				id = acquire()
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			imageURL := func() string {
				code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
				if code != 200 {
					t.Fatal("RSS status", code)
				}
				var doc struct {
					Channel struct {
						Items []struct {
							Chapters struct {
								Chapters []struct {
									Image string `xml:"image,attr"`
								} `xml:"chapter"`
							} `xml:"chapters"`
						} `xml:"item"`
					} `xml:"channel"`
				}
				catMust(t, xml.Unmarshal(b, &doc))
				if len(doc.Channel.Items) != 1 || len(doc.Channel.Items[0].Chapters.Chapters) != 1 {
					t.Fatalf("missing inline chapters: %s", b)
				}
				return doc.Channel.Items[0].Chapters.Chapters[0].Image
			}
			first := imageURL()
			if warmWithImage {
				if !strings.Contains(first, "/asset/"+id) {
					t.Fatal("positive control missing image", first)
				}
				catMust(t, os.WriteFile(testCompanionPath(t, r, id), bytes.Repeat([]byte("x"), len(art)), 0640))
				code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
				if code != 404 {
					t.Fatal("damaged child served", code)
				}
				if after := imageURL(); after != "" {
					t.Errorf("stale image advertised after corruption: %s, direct asset=%d", after, code)
				}
			} else {
				if first != "" {
					t.Fatal("missing-child control unexpected image", first)
				}
				id = acquire()
				code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
				if code != 200 {
					t.Fatal("acquired child not served", code)
				}
				if after := imageURL(); !strings.Contains(after, "/asset/"+id) {
					t.Errorf("image missing after acquisition: %q, direct asset=%d", after, code)
				}
			}
		})
	}
}

func TestIndependentShowArtworkRoles(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, "")
	f, e := ParseFeed([]byte(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Example</title><image><url>https://example.invalid/rss.png</url><title>Distinct illustration</title><description>Artwork description</description><link>https://example.org/illustration</link></image><itunes:image href="https://example.invalid/itunes.png"/><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), f))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	red := independentArt(t, color.RGBA{R: 255, A: 255})
	blue := independentArt(t, color.RGBA{B: 255, A: 255})
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/rss.png":
			return syntheticResponse(req, red, "image/png"), nil
		case "/itunes.png":
			return syntheticResponse(req, blue, "image/png"), nil
		}
		t.Fatalf("unexpected fetch %s", req.URL.Path)
		return nil, nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for i := 0; i < 2; i++ {
		_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
	}
	// A real management sidecar is available, but cannot substitute for a
	// publisher role when the role observation is absent.
	complete, e := acquireCatalogueCover(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if !complete {
		t.Fatal("sidecar acquisition incomplete")
	}
	_, e = catalogueCover(ctx, r, testPodcastID)
	catMust(t, e)
	var n int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT count(DISTINCT sha256) FROM companion_assets WHERE kind='artwork' AND episode_id IS NULL AND state='retained'").Scan(&n)
	}))
	if n != 2 {
		t.Fatal("distinct retained show artwork control", n)
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatal("feed", code)
	}
	// Decode namespace-aware tokens: the unqualified struct tag also matches
	// itunes:image and can overwrite the RSS struct field.
	dec := xml.NewDecoder(bytes.NewReader(b))
	var standard, itunes string
	for {
		tok, e := dec.Token()
		if e == io.EOF {
			break
		}
		catMust(t, e)
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "image" {
			continue
		}
		if start.Name.Space == "" {
			var im struct {
				URL         string `xml:"url"`
				Title       string `xml:"title"`
				Description string `xml:"description"`
				Link        string `xml:"link"`
			}
			catMust(t, dec.DecodeElement(&im, &start))
			if im.Title != "Distinct illustration" || im.Description != "Artwork description" || im.Link != "https://example.org/illustration" {
				t.Fatal("original image metadata missing", im)
			}
			standard = im.URL
		}
		if start.Name.Space == "http://www.itunes.com/dtds/podcast-1.0.dtd" {
			for _, a := range start.Attr {
				if a.Name.Local == "href" {
					itunes = a.Value
				}
			}
		}
	}
	if standard == "" || itunes == "" {
		t.Fatalf("missing artwork role: %s", b)
	}
	if standard == itunes {
		t.Errorf("2 retained originals but identical RSS/iTunes artwork URL: %s", standard)
	}
	checkColour := func(link string, wantRed bool) {
		t.Helper()
		code, h, b := g.exchange(t, "GET", strings.TrimPrefix(link, g.server.URL), cred, nil, nil)
		if code != 200 || h.Get("Content-Type") != "image/jpeg" {
			t.Fatal("artwork asset", code)
		}
		im, e := jpeg.Decode(bytes.NewReader(b))
		catMust(t, e)
		r, _, bl, _ := im.At(0, 0).RGBA()
		if (r > bl) != wantRed {
			t.Fatal("wrong artwork association")
		}
	}
	checkColour(standard, true)
	checkColour(itunes, false)
	readRoles := func() (string, string) {
		t.Helper()
		code, _, raw := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if code != 200 || bytes.Contains(raw, []byte("example.invalid")) {
			t.Fatal("role feed unavailable or private source present", code)
		}
		var doc rssDocument
		catMust(t, xml.Unmarshal(raw, &doc))
		var a, b string
		if doc.Channel.Image != nil {
			a = doc.Channel.Image.URL
		}
		if doc.Channel.ITunesImage != nil {
			b = doc.Channel.ITunesImage.Href
		}
		return a, b
	}
	refresh := func() {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		scope := feedScope{requested: m.FeedURL, effective: m.FeedURL, source: int64(m.SourceGeneration), generation: int64(m.Generation)}
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, f))
	}
	// Simulate older unclassified roles and re-observe the identical feed.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM artwork_roles WHERE episode_key=''`); return e }))
	if a, b := readRoles(); a != "" || b != "" {
		t.Fatal("artwork role invented without publisher evidence", a, b)
	}
	if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/cover.jpg", cred, nil, nil); code != 404 {
		t.Fatal("obsolete cover resource admitted", code)
	}
	grant := issueURLGrant(t, g, testPodcastID, "")
	if code, _, _ := fetchURLResource(t, g, rssURLPath(grant, testPodcastID, "/cover.jpg"), nil); code != 404 {
		t.Fatal("obsolete URL-grant cover resource admitted", code)
	}
	g.action(t, path, "revoke", grant.id, 303)
	refresh()
	if a, b := readRoles(); a != standard || b != itunes {
		t.Fatal("same snapshot did not recover roles", a, b)
	}
	f.Channel.ITunesImage = ""
	refresh()
	if a, b := readRoles(); a != standard || b != "" {
		t.Fatal("withdrawn role incorrectly advertised", a, b)
	}
	f.Channel.ITunesImage = f.Channel.Image.URL
	refresh()
	if a, b := readRoles(); a != standard || b != standard {
		t.Fatal("same retained original not shared", a, b)
	}
	f.Channel.ITunesImage = "https://example.invalid/itunes.png"
	refresh()
	if a, b := readRoles(); a != standard || b != itunes {
		t.Fatal("roles not restored", a, b)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	// A rotated source cannot use an old version association without a
	// fresh successful body observation under the new source generation.
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/rotated"))
	refresh()
	if a, b := readRoles(); a != "" || b != "" {
		t.Fatal("old source presented as new", a, b)
	}
	for range 2 {
		_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
	}
	if a, b := readRoles(); a != standard || b != itunes {
		t.Fatal("new source failed to requalify", a, b)
	}
	// Verify the exact roles survive each backup representation, while
	// credentials are newly granted and the original asset IDs stay stable.
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	wantA, wantB := strings.TrimPrefix(standard, g.server.URL), strings.TrimPrefix(itunes, g.server.URL)
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		root := t.TempDir()
		restCfg := cfg
		restCfg.ConfigDir = privateTestDir(t, filepath.Join(root, "config"))
		restCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(root, "media"), restCfg.MediaPermissionProfile)
		catMust(t, restoreArchiveMode(ctx, restCfg, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, restCfg.ConfigDir, restCfg.MediaDir, false)
		catMust(t, e)
		g = newRSSNativeTLS(t, rest)
		g.action(t, "/distribution", "enable", "", 303)
		g.action(t, path, "enable", "", 303)
		cred = g.action(t, path, "create", "", 200)
		a, b := readRoles()
		_, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if !bytes.Contains(body, []byte("<description>Artwork description</description>")) {
			t.Fatal("restore lost image description")
		}
		if strings.TrimPrefix(a, g.server.URL) != wantA || strings.TrimPrefix(b, g.server.URL) != wantB {
			t.Fatal("restore lost artwork associations", a, b)
		}
		checkColour(a, true)
		checkColour(b, false)
		g.server.Close()
		g.delivery.stopAndWait()
		catMust(t, rest.Close())
	}
}

func independentLargeSubtitle(reverse bool) []byte {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	start, end := "00:00:00.000", "00:00:01.000"
	if reverse {
		start, end = end, start
	}
	text := strings.Repeat("Ordinary synthetic caption with words. ", 120)
	for i := 0; b.Len() <= int(maxCompanionBytes); i++ {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, start, end, text)
	}
	return []byte(b.String())
}

func TestIndependentSubtitleAndLargeText(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		body       []byte
		want       bool
	}{{"valid-vtt", "text/vtt", []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nOrdinary subtitle.\n\n"), true}, {"invalid-vtt", "text/vtt", []byte("WEBVTTgarbage\n\nnot a time --> not a time\nOrdinary subtitle.\n\n"), false}, {"invalid-srt", "application/x-subrip", []byte("1\nnot a time --> not a time\nOrdinary subtitle.\n\n"), false}, {"large-reversed-vtt", "text/vtt", independentLargeSubtitle(true), false}, {"small-percent", "text/plain", []byte("Ordinary survey says 50% of listeners agree.\n"), true}, {"large-percent", "text/plain", []byte(strings.Repeat("Ordinary survey says 50% of listeners agree.\n", int(maxCompanionBytes)/44+1000)), true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, media := companionPendingFixture(t, fmt.Sprintf(`<podcast:transcript url="https://example.invalid/transcript" type="%s"/>`, tc.mime))
			audio, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/audio.mp3" {
					return syntheticResponse(req, audio, "audio/mpeg"), nil
				}
				return syntheticResponse(req, tc.body, tc.mime), nil
			})
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
			catMust(t, e)
			var id, hash string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT asset_id,sha256 FROM companion_assets WHERE kind='transcript' AND state='retained'").Scan(&id, &hash)
			}))
			if hash != catalogueDigest(tc.body) {
				t.Fatal("wrong retained hash")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			req, e := http.NewRequest("GET", g.server.URL+"/archive/"+testPodcastID+"/asset/"+id, nil)
			catMust(t, e)
			req.SetBasicAuth(cred.user, cred.secret)
			tlsClient := *g.server.Client()
			tlsClient.Timeout = 40 * time.Second
			res, e := tlsClient.Do(req)
			catMust(t, e)
			b, e := io.ReadAll(io.LimitReader(res.Body, int64(len(tc.body))+1))
			catMust(t, e)
			catMust(t, res.Body.Close())
			code := res.StatusCode
			t.Logf("retained %d bytes; authenticated asset status %d; delivered %d bytes", len(tc.body), code, len(b))
			if (code == 200) != tc.want {
				t.Errorf("wanted delivery=%t, status=%d", tc.want, code)
			}
			if code == 200 && tc.want && !bytes.Equal(b, tc.body) {
				t.Error("projection differs")
			}
		})
	}
}
