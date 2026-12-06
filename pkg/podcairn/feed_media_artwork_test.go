package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaRSSArtworkScope(t *testing.T) {
	const direct = `<m:thumbnail xml:base="../art/" url="cover.png"/>`
	const canonical = `<i:image href="https://assets.example/itunes.png"/>`
	for _, tc := range []struct{ name, decl, want string }{
		{"direct", direct, "https://publisher.example/art/cover.png"},
		{"same", direct + `<m:thumbnail url="https://publisher.example/art/cover.png"/>`, "https://publisher.example/art/cover.png"},
		{"conflict", direct + `<m:thumbnail url="https://assets.example/other.png"/>`, ""},
		{"reverse", `<m:thumbnail url="https://assets.example/other.png"/>` + direct, ""},
		{"timed", `<m:thumbnail time="00:00:02" url="https://assets.example/other.png"/>`, ""},
		{"grouped", `<m:group>` + direct + `</m:group>`, ""},
		{"content", `<m:content medium="video" url="https://assets.example/video.mp4">` + direct + `</m:content>`, ""},
		{"bad-base", `<m:thumbnail xml:base="https://publisher.example/%zz/" url="cover.png"/>`, ""},
		{"wrong-namespace", `<x:thumbnail url="https://assets.example/other.png"/>`, ""},
		{"unqualified", `<m:thumbnail x:url="https://assets.example/other.png"/>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<rss xmlns:m="` + mediaRSSNamespace + `" xmlns:i="` + itunesNS + `" xmlns:x="urn:synthetic"><channel><title>Series</title>` + tc.decl + canonical + `<item><guid>recording</guid><enclosure url="https://media.example/audio.mp3"/>` + tc.decl + canonical + `</item></channel></rss>`
			f, e := parseFeedScoped([]byte(body), nil, mediaRSSFeedURL)
			catMust(t, e)
			if f.Channel.MediaImage != tc.want || f.Channel.Items[0].MediaImage != tc.want || f.Channel.ImageURL() != "https://assets.example/itunes.png" || f.Channel.Items[0].ITunesImage.Href != "https://assets.example/itunes.png" {
				t.Fatal("wrong artwork authority")
			}
			if !strings.Contains(f.Channel.PublisherMetadata, "thumbnail") || !strings.Contains(f.Channel.Items[0].PublisherMetadata, "thumbnail") {
				t.Fatal("raw thumbnail evidence lost")
			}
		})
	}
}

func TestMediaRSSArtworkRolesRestore(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	audio := readSemanticFixture(t, "media/plain.mp3")
	const source = "https://publisher.example/series/feed.xml"
	const shared = "https://assets.example/episode.png"
	const show = "https://assets.example/show.png?edition=sample-marker"
	const alternate = "https://assets.example/other.png"
	images := map[string][]byte{}
	projections := map[string][]byte{}
	for i, loc := range []string{shared, show, alternate} {
		im := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				im.Set(x, y, color.RGBA{R: uint8(40 + i*60), G: 60, B: 150, A: 255})
			}
		}
		var b bytes.Buffer
		catMust(t, png.Encode(&b, im))
		images[loc] = b.Bytes()
		v, e := safeCover(b.Bytes())
		catMust(t, e)
		projections[loc] = v
	}
	showArt := `<m:thumbnail url="` + show + `"/>`
	itemArt := `<i:image href="` + shared + `"/><m:thumbnail url="` + shared + `"/>`
	makeFeed := func(showArt, itemArt string, withItem bool) string {
		body := `<rss xmlns:m="` + mediaRSSNamespace + `" xmlns:i="` + itunesNS + `"><channel><title>Series</title>` + showArt + `<m:description type="plain">Distinct show description</m:description><description>Canonical show notes</description>`
		if withItem {
			body += `<item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/audio.mp3"/>` + itemArt + `<m:thumbnail time="00:00:01" url="https://assets.example/timed.png"/><m:group><m:thumbnail url="https://assets.example/grouped.png"/></m:group><m:description>Distinct episode description</m:description><description>Canonical episode notes</description></item>`
		}
		return body + `</channel></rss>`
	}
	current := makeFeed(showArt, itemArt, true)
	calls := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		loc := req.URL.String()
		calls[loc]++
		if loc == source {
			return syntheticResponse(req, []byte(current), "application/rss+xml"), nil
		}
		if loc == "https://media.example/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		if b, ok := images[loc]; ok {
			return syntheticResponse(req, b, "image/png"), nil
		}
		t.Fatal("unassociated thumbnail or metadata fetched")
		return nil, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	acquire := func() {
		t.Helper()
		for i := 0; i < 8; i++ {
			done, e := acquireCompanion(ctx, r, client, id, newPassBudget(media))
			catMust(t, e)
			if done {
				return
			}
		}
		t.Fatal("artwork queue did not converge")
	}
	acquire()
	if calls[shared] != 1 || calls[show] != 1 {
		t.Fatal("shared role duplicate or missing acquisition", calls)
	}
	// Inspect exactly owned original image bytes (not only the JPEG presentation).
	originalIDs := map[string]string{}
	checkOriginals := func(rr *archiveRoots, expected int) {
		t.Helper()
		var found = map[string]string{}
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT asset_id,locator,sha256 FROM companion_assets WHERE podcast_id=? AND kind='artwork' AND state='retained'`, id)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var aid, loc, digest string
				if e = rows.Scan(&aid, &loc, &digest); e != nil {
					return e
				}
				if digest != catalogueDigest(images[loc]) {
					t.Fatal("image digest changed")
				}
				found[loc] = aid
			}
			return rows.Err()
		}))
		if len(found) != expected {
			t.Fatal("original artwork lost", len(found), expected)
		}
		for loc, aid := range found {
			if old := originalIDs[loc]; old != "" && old != aid {
				t.Fatal("asset identity changed")
			}
			originalIDs[loc] = aid
			root, e := os.Readlink(anchorDir(rr.media))
			catMust(t, e)
			original, e := os.ReadFile(filepath.Join(root, archivePrivate, protectedFolder(id), companionFilename(aid)))
			catMust(t, e)
			if !bytes.Equal(original, images[loc]) {
				t.Fatal("original image changed")
			}
		}
	}
	checkOriginals(r, 2)
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	enable := func(g *rssTestGateway) rssTestCredential {
		g.action(t, "/distribution", "enable", "", 303)
		g.action(t, manage, "enable", "", 303)
		return g.action(t, manage, "create", "", 200)
	}
	cred := enable(g)
	checkFeed := func(g *rssTestGateway, cred rssTestCredential, want map[string]string) {
		t.Helper()
		code, _, raw := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
		if code != 200 {
			t.Fatal("RSS failed", code)
		}
		if bytes.Contains(raw, []byte("sample-marker")) || bytes.Contains(raw, []byte("assets.example")) || !bytes.Contains(raw, []byte("<description>Canonical episode notes</description>")) || !bytes.Contains(raw, []byte("<media:description>Distinct episode description</media:description>")) {
			t.Fatal("metadata role or confidentiality failure")
		}
		d := xml.NewDecoder(bytes.NewReader(raw))
		scope := "show"
		got := map[string]string{}
		for {
			tok, e := d.Token()
			if e == io.EOF {
				break
			}
			catMust(t, e)
			switch x := tok.(type) {
			case xml.StartElement:
				if x.Name == (xml.Name{Local: "item"}) {
					scope = "episode"
				}
				role, attr := "", ""
				if x.Name == (xml.Name{Space: mediaRSSNamespace, Local: "thumbnail"}) {
					role, attr = "media", "url"
				}
				if x.Name == (xml.Name{Space: itunesNS, Local: "image"}) {
					role, attr = "itunes", "href"
				}
				if role != "" {
					key := scope + ":" + role
					if _, ok := got[key]; ok {
						t.Fatal("duplicate role")
					}
					got[key] = unqualifiedAttribute(x.Attr, attr)
				}
			case xml.EndElement:
				if x.Name == (xml.Name{Local: "item"}) {
					scope = "show"
				}
			}
		}
		if len(got) != len(want) {
			t.Fatalf("role inventory %v, want %v", got, want)
		}
		for role, loc := range want {
			u, e := url.Parse(got[role])
			catMust(t, e)
			if u.Path != "/archive/"+id+"/asset/"+originalIDs[loc] {
				t.Fatal("wrong scoped role original", role)
			}
			code, _, b := g.exchange(t, "GET", u.RequestURI(), cred, nil, nil)
			if code != 200 || !bytes.Equal(b, projections[loc]) {
				t.Fatal("wrong qualified artwork", role, code)
			}
			code, _, _ = g.exchange(t, "GET", u.RequestURI(), rssTestCredential{}, nil, nil)
			if code != 401 {
				t.Fatal("unauthenticated artwork")
			}
		}
	}
	first := map[string]string{"show:media": show, "episode:itunes": shared, "episode:media": shared}
	checkFeed(g, cred, first)
	// Explicit absence and disagreement suppress only the observed role.
	current = makeFeed("", itemArt+`<m:thumbnail url="`+alternate+`"/>`, true)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	checkFeed(g, cred, map[string]string{"episode:itunes": shared})
	checkOriginals(r, 2)
	current = makeFeed(showArt, `<i:image href="`+shared+`"/><m:thumbnail url="`+alternate+`"/>`, true)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	acquire()
	checkOriginals(r, 3)
	final := map[string]string{"show:media": show, "episode:itunes": shared, "episode:media": alternate}
	checkFeed(g, cred, final)
	// Withdrawal is not a new artwork absence observation for the episode.
	current = makeFeed(showArt, "", false)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	checkFeed(g, cred, final)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		name := "physical"
		if logical {
			name = "logical"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			dst := cfg
			dst.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
			dst.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), dst.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, logical))
			rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			defer rr.Close()
			checkOriginals(rr, 3)
			gg := newRSSNativeTLS(t, rr)
			defer func() { gg.server.Close(); gg.delivery.stopAndWait() }()
			cc := enable(gg)
			checkFeed(gg, cc, final)
		})
	}
}
