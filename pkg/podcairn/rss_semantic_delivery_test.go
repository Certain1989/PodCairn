package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Independently decode the served XML by namespace URI rather than sharing the
// renderer's wire structs or comparing strings containing namespace prefixes.
type semanticFixtureRef struct {
	URL      string `xml:"url,attr"`
	MIME     string `xml:"type,attr"`
	Language string `xml:"language,attr"`
	Relation string `xml:"rel,attr"`
}
type semanticFixtureImage struct {
	Href string `xml:"href,attr"`
}
type semanticFixtureDoc struct {
	Channel struct {
		Title    string `xml:"title"`
		Language string `xml:"language"`
		Author   string `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd author"`
		Category struct {
			Text string `xml:"text,attr"`
		} `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd category"`
		Funding struct {
			URL  string `xml:"url,attr"`
			Text string `xml:",chardata"`
		} `xml:"https://podcastindex.org/namespace/1.0 funding"`
		Artwork  semanticFixtureImage `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
		RSSImage struct {
			URL   string `xml:"url"`
			Title string `xml:"title"`
			Link  string `xml:"link"`
		} `xml:"image"`
		Items []struct {
			Title string `xml:"title"`
			GUID  struct {
				Value     string `xml:",chardata"`
				Permanent string `xml:"isPermaLink,attr"`
			} `xml:"guid"`
			Date        string               `xml:"pubDate"`
			Description string               `xml:"description"`
			Encoded     string               `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
			Duration    string               `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
			Artwork     semanticFixtureImage `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
			Chapters    []semanticFixtureRef `xml:"https://podcastindex.org/namespace/1.0 chapters"`
			Transcripts []semanticFixtureRef `xml:"https://podcastindex.org/namespace/1.0 transcript"`
			Enclosure   struct {
				URL    string `xml:"url,attr"`
				MIME   string `xml:"type,attr"`
				Length int64  `xml:"length,attr"`
			} `xml:"enclosure"`
			Episode string `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd episode"`
			Season  string `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd season"`
			Person  struct {
				Role  string `xml:"role,attr"`
				Group string `xml:"group,attr"`
				Name  string `xml:",chardata"`
			} `xml:"https://podcastindex.org/namespace/1.0 person"`
		} `xml:"item"`
	} `xml:"channel"`
}

type semanticFixtureWant struct {
	Channel struct {
		Title, Language, Author, Category, Funding string
		ArtworkRoles                               []string `json:"artwork_roles"`
	}
	Episodes []struct {
		GUID                         string `json:"publisher_guid"`
		Title, Description, Duration string
		Date                         string   `json:"published_utc"`
		Content                      string   `json:"content_text"`
		MIME                         string   `json:"enclosure_type"`
		Resources                    []string `json:"local_resources"`
		Unavailable                  []string `json:"unavailable_resources"`
		ChapterTitles                []string `json:"chapter_titles"`
		CaptionLanguage              string   `json:"caption_language"`
	}
	Private []string `json:"preserve_privately"`
	Omit    []string `json:"omit_from_consumer"`
}

func readSemanticFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, e := os.ReadFile("testdata/" + path)
	catMust(t, e)
	return b
}

func semanticNoteText(t *testing.T, note string) string {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader("<note>" + note + "</note>"))
	var text strings.Builder
	for {
		tok, e := d.Token()
		if e == io.EOF {
			break
		}
		catMust(t, e)
		if v, ok := tok.(xml.CharData); ok {
			text.Write(v)
		}
	}
	return strings.Join(strings.Fields(text.String()), " ")
}

func TestRSSSemanticFixtureDelivery(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	source := readSemanticFixture(t, "rss-semantics/source.xml")
	var want semanticFixtureWant
	catMust(t, json.Unmarshal(readSemanticFixture(t, "rss-semantics/expected.json"), &want))
	audio := map[string][]byte{"Second survey": readSemanticFixture(t, "media/aac.m4a"), "First survey": readSemanticFixture(t, "media/plain.mp3")}
	chapters := readSemanticFixture(t, "rss-semantics/chapters.json")
	captions := readSemanticFixture(t, "rss-semantics/transcript.vtt")
	// Unique original artwork and separately expected qualified JPEG bytes for
	// all four roles. A fallback to a different role must fail the comparison.
	images := map[string][]byte{}
	projections := map[string][]byte{}
	for i, name := range []string{"rss-cover.png", "itunes-cover.png", "episode.png", "chapter.png"} {
		im := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				im.Set(x, y, color.RGBA{R: uint8(50 + i*55), G: uint8(20 + i*20), B: 100, A: 255})
			}
		}
		var b bytes.Buffer
		catMust(t, png.Encode(&b, im))
		images[name] = b.Bytes()
		// Independently encode the known, complete synthetic raster. Do not
		// use the production qualification path to compute its own oracle.
		var projected bytes.Buffer
		catMust(t, jpeg.Encode(&projected, im, &jpeg.Options{Quality: 85}))
		projections[name] = projected.Bytes()
	}
	var requests, missingRequests atomic.Int64
	var feed = source
	// Synthetic publisher: no live network, no credential forwarding, and no
	// successful response for the explicitly unavailable transcript.
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if req.Header.Get("Authorization") != "" {
			return nil, errors.New("unexpected upstream credential")
		}
		switch req.URL.Host + req.URL.Path {
		case "publisher.example/feed":
			return syntheticResponse(req, feed, "application/rss+xml"), nil
		case "media.example/survey-2.m4a":
			return syntheticResponse(req, audio["Second survey"], "audio/mp4"), nil
		case "media.example/survey-1.mp3":
			return syntheticResponse(req, audio["First survey"], "audio/mpeg"), nil
		case "assets.example/chapters.json":
			return syntheticResponse(req, chapters, "application/json+chapters"), nil
		case "assets.example/transcript.vtt":
			return syntheticResponse(req, captions, "text/vtt"), nil
		case "assets.example/missing.txt":
			missingRequests.Add(1)
			res := syntheticResponse(req, []byte("Unavailable"), "text/plain")
			res.StatusCode = 404
			return res, nil
		}
		if req.URL.Host == "assets.example" {
			if b, ok := images[filepath.Base(req.URL.Path)]; ok {
				return syntheticResponse(req, b, "image/png"), nil
			}
		}
		return nil, errors.New("unexpected synthetic publisher request")
	})
	podcast, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/feed")
	catMust(t, e)
	for range want.Episodes {
		j, e := nextCatalogueJob(ctx, r.catalogue, podcast)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	}
	_, e = acquireCatalogueCover(ctx, r, client, podcast, newPassBudget(media))
	catMust(t, e)
	failures := 0
	for i := 0; i < 20; i++ {
		done, e := acquireCompanion(ctx, r, client, podcast, newPassBudget(media))
		if done {
			break
		}
		if e != nil {
			failures++
			if missingRequests.Load() != 1 || failures != 1 {
				t.Fatal("unexpected companion acquisition failure")
			}
		}
		if i == 19 {
			t.Fatal("companion queue did not converge")
		}
	}
	if failures != 1 || missingRequests.Load() != 1 {
		t.Fatal("unavailable transcript fixture not exercised")
	}
	// Capture the original allocation once, then compare every later archive
	// against that identity and the independent publisher fixtures.
	idByGUID := map[string]string{}
	originalAssetIDs := map[string]string{}
	assertOriginals := func(t *testing.T, r *archiveRoots, captureBaseline bool) {
		t.Helper()
		var text strings.Builder
		type original struct {
			id, locator, storage, hash string
			body                       []byte
		}
		var originals []original
		actualEpisodes := 0
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT guid,episode_id,current_locator FROM episodes WHERE podcast_id=?`, podcast)
			if e != nil {
				return e
			}
			for rows.Next() {
				var guid, id, locator string
				if e = rows.Scan(&guid, &id, &locator); e != nil {
					rows.Close()
					return e
				}
				if old, ok := idByGUID[guid]; ok && old != id {
					t.Fatal("episode identity changed")
				}
				if captureBaseline {
					idByGUID[guid] = id
				} else if idByGUID[guid] != id {
					t.Fatal("unexpected episode identity after original allocation")
				}
				actualEpisodes++
				text.WriteString(locator)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
			rows, e = q.QueryContext(ctx, `SELECT asset_id,locator,storage_kind,sha256,body FROM companion_assets WHERE podcast_id=? AND state='retained'`, podcast)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var v original
				if e = rows.Scan(&v.id, &v.locator, &v.storage, &v.hash, &v.body); e != nil {
					return e
				}
				originals = append(originals, v)
			}
			return rows.Err()
		}))
		seen := map[string]bool{}
		for _, v := range originals {
			b := v.body
			if v.storage == "file" {
				p := filepath.Join(anchorDir(r.private), protectedFolder(podcast), companionFilename(v.id))
				var e error
				b, e = os.ReadFile(p)
				catMust(t, e)
			}
			if catalogueDigest(b) != v.hash {
				t.Fatal("private original digest changed")
			}
			text.Write(b)
			var expected []byte
			switch v.locator {
			case "https://assets.example/chapters.json":
				expected = chapters
			case "https://assets.example/transcript.vtt":
				expected = captions
			default:
				if strings.HasPrefix(v.locator, "https://assets.example/") {
					expected = images[filepath.Base(v.locator)]
				}
			}
			if expected != nil {
				if !bytes.Equal(b, expected) {
					t.Fatal("publisher companion bytes changed")
				}
				if old, ok := originalAssetIDs[v.locator]; ok && old != v.id {
					t.Fatal("companion identity changed")
				}
				if captureBaseline {
					originalAssetIDs[v.locator] = v.id
				} else if originalAssetIDs[v.locator] != v.id {
					t.Fatal("unexpected companion identity after original allocation")
				}
				seen[v.locator] = true
			}
		}
		if len(seen) != 6 || len(idByGUID) != len(want.Episodes) || actualEpisodes != len(want.Episodes) {
			t.Fatalf("retained companion originals=%d; episode identities=%d", len(seen), actualEpisodes)
		}
		for _, marker := range want.Private {
			if !strings.Contains(text.String(), marker) {
				t.Fatalf("private fixture evidence missing: %s", marker)
			}
		}
	}
	assertOriginals(t, r, true)
	var upstreamDuringDelivery atomic.Int64
	gateway := func(t *testing.T, r *archiveRoots) *rssTestGateway {
		return newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, app *App) {
			app.Client = fixtureHTTP(func(_ *http.Request) (*http.Response, error) {
				upstreamDuringDelivery.Add(1)
				return nil, errors.New("delivery must be offline")
			})
		})
	}
	// Compare the complete independently decoded projection, not just a
	// few expected substrings. Normalized resource suffixes remain stable
	// under grant rotation, process restart, and physical/logical restore.
	manage := "/podcasts/" + publicID(podcast) + "/distribution"
	enable := func(t *testing.T, g *rssTestGateway) (rssTestCredential, rssCredential) {
		g.action(t, "/settings/distribution", "enable", "", 303)
		g.action(t, manage, "enable", "", 303)
		return g.action(t, manage, "create", "", 200), issueURLGrant(t, g, podcast, "")
	}
	var originalProjection *semanticFixtureDoc
	var resourcePaths []string
	verify := func(t *testing.T, g *rssTestGateway, basic rssTestCredential, grant rssCredential, full bool) {
		t.Helper()
		base := g.server.URL + "/archive/" + podcast
		private := grant.base(g.server.URL, podcast)
		status, h, body := rssProofExchange(t, g, "GET", "/archive/"+podcast+"/feed.xml", basic, nil)
		if status != 200 || h.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("Basic fixture feed status %d", status)
		}
		status, h, urlBody := rssProofExchange(t, g, "GET", rssURLPath(grant, podcast, "/feed.xml"), rssTestCredential{}, nil)
		if status != 200 {
			t.Fatalf("URL fixture feed status %d", status)
		}
		requireURLPrivate(t, h)
		if !bytes.Equal(body, bytes.ReplaceAll(urlBody, []byte(private), []byte(base))) {
			t.Fatal("credential forms differ in projected semantics")
		}
		for _, marker := range append(slices.Clone(want.Omit), basic.user, basic.secret, grant.secret) {
			if bytes.Contains(body, []byte(marker)) {
				t.Fatal("private data in Basic projection")
			}
		}
		for _, marker := range want.Omit {
			if bytes.Contains(urlBody, []byte(marker)) {
				t.Fatal("private data in URL projection")
			}
		}
		var normalized semanticFixtureDoc
		catMust(t, xml.Unmarshal(bytes.ReplaceAll(body, []byte(base), []byte("ARCHIVE")), &normalized))
		if originalProjection == nil {
			originalProjection = &normalized
		} else if !reflect.DeepEqual(*originalProjection, normalized) {
			t.Fatal("archive semantics changed across withdrawal, rotation, restart or restore")
		}
		var doc semanticFixtureDoc
		catMust(t, xml.Unmarshal(body, &doc))
		c := doc.Channel
		if c.Title != want.Channel.Title {
			t.Fatal("channel title differs from independent fixture")
		}
		if c.Language != want.Channel.Language {
			t.Fatal("channel language differs from independent fixture")
		}
		if c.Author != want.Channel.Author {
			t.Fatal("channel author differs from independent fixture")
		}
		if c.Category.Text != want.Channel.Category {
			t.Fatal("channel category differs from independent fixture")
		}
		if c.Funding.URL != want.Channel.Funding || c.Funding.Text != "Support the show" {
			t.Fatal("channel funding differs from independent fixture")
		}
		if len(c.Items) != len(want.Episodes) {
			t.Fatal("channel episode count differs from independent fixture")
		}
		if c.RSSImage.Title != "Field Notes" || c.RSSImage.Link != "https://publisher.example/show" {
			t.Fatal("RSS image semantics differ from independent fixture")
		}
		paths := map[string]bool{}
		// Fetch every role through both auth forms. Verify exact declared local
		// identity, bytes or qualified projection, HTTP length, type and digest.
		fetch := func(link, typ string, expected []byte) []byte {
			t.Helper()
			suffix, ok := strings.CutPrefix(link, base)
			if !ok || (!strings.HasPrefix(suffix, "/asset/") && !strings.HasPrefix(suffix, "/media/")) || paths[suffix] {
				t.Fatalf("wrong or duplicated local resource role: type=%s local=%t duplicate=%t empty=%t", typ, ok, paths[suffix], link == "")
			}
			paths[suffix] = true
			var data []byte
			for _, auth := range []struct {
				path string
				cred rssTestCredential
				url  bool
			}{{"/archive/" + podcast + suffix, basic, false}, {rssURLPath(grant, podcast, suffix), rssTestCredential{}, true}} {
				status, h, b := rssProofExchange(t, g, "GET", auth.path, auth.cred, nil)
				if status != 200 || h.Get("Content-Type") != typ || h.Get("Content-Length") != fmt.Sprint(len(b)) || h.Get("ETag") != `"`+catalogueDigest(b)+`"` || len(b) == 0 {
					t.Fatalf("resource HTTP contract failed: %s %d", typ, status)
				}
				if auth.url {
					requireURLPrivate(t, h)
				}
				for _, marker := range want.Omit {
					if bytes.Contains(b, []byte(marker)) {
						t.Fatal("private data in resource")
					}
				}
				if full {
					status, hh, empty := rssProofExchange(t, g, "HEAD", auth.path, auth.cred, nil)
					if status != 200 || len(empty) != 0 || hh.Get("Content-Length") != fmt.Sprint(len(b)) || hh.Get("Content-Type") != typ || hh.Get("ETag") != h.Get("ETag") {
						t.Fatal("resource HEAD differs")
					}
					if auth.url {
						requireURLPrivate(t, hh)
					}
					n := min(16, len(b))
					status, hh, part := rssProofExchange(t, g, "GET", auth.path, auth.cred, http.Header{"Range": {"bytes=0-" + fmt.Sprint(n-1)}})
					if status != 206 || !bytes.Equal(part, b[:n]) || hh.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", n-1, len(b)) {
						t.Fatal("resource range differs")
					}
					if auth.url {
						requireURLPrivate(t, hh)
					}
				}
				if auth.url {
					if typ == "application/json+chapters" {
						b = bytes.ReplaceAll(b, []byte(private), []byte(base))
					}
					if !bytes.Equal(data, b) {
						t.Fatal("resource differs between credential forms")
					}
				} else {
					data = b
				}
			}
			if expected != nil && !bytes.Equal(data, expected) {
				t.Fatalf("resource bytes or artwork role differ: %s", typ)
			}
			return data
		}
		var showRoles []string
		if c.RSSImage.URL != "" {
			fetch(c.RSSImage.URL, "image/jpeg", projections["rss-cover.png"])
			showRoles = append(showRoles, "rss")
		}
		if c.Artwork.Href != "" {
			fetch(c.Artwork.Href, "image/jpeg", projections["itunes-cover.png"])
			showRoles = append(showRoles, "itunes")
		}
		if !slices.Equal(showRoles, want.Channel.ArtworkRoles) {
			t.Fatal("show artwork roles differ")
		}
		// Ordinals preserve the established chronological allocation order, not
		// the mutable ordering of the publisher's most recent feed document.
		if c.Items[0].Title != "First survey" || c.Items[1].Title != "Second survey" {
			t.Fatal("archive ordinal order changed")
		}
		for _, w := range want.Episodes {
			var found bool
			for _, v := range c.Items {
				if v.GUID.Value != "urn:podcairn:"+idByGUID[w.GUID] {
					continue
				}
				found = true
				date, e := time.Parse(time.RFC1123Z, v.Date)
				catMust(t, e)
				if v.Title != w.Title {
					t.Fatal("episode title differs from independent fixture")
				}
				if v.Description != w.Description {
					t.Fatal("episode description differs from independent fixture")
				}
				if date.UTC().Format(time.RFC3339) != w.Date {
					t.Fatal("episode publication date differs from independent fixture")
				}
				if v.Duration != w.Duration {
					t.Fatal("episode duration differs from independent fixture")
				}
				if v.GUID.Permanent != "false" {
					t.Fatal("local episode GUID incorrectly marked permanent")
				}
				if v.Enclosure.MIME != w.MIME {
					t.Fatal("episode enclosure MIME differs from independent fixture")
				}
				if v.Enclosure.Length != int64(len(audio[w.Title])) {
					t.Fatal("episode enclosure length differs from original fixture")
				}
				if v.Enclosure.URL != base+"/media/"+idByGUID[w.GUID] {
					t.Fatal("episode enclosure does not use original local identity")
				}
				if semanticNoteText(t, v.Encoded) != w.Content {
					t.Fatal("episode note semantics differ from independent fixture")
				}
				fetch(v.Enclosure.URL, w.MIME, audio[w.Title])
				roles := []string{"enclosure"}
				if v.Artwork.Href != "" {
					fetch(v.Artwork.Href, "image/jpeg", projections["episode.png"])
					roles = append(roles, "artwork")
				}
				if len(v.Chapters) != 0 {
					if len(v.Chapters) != 1 || v.Chapters[0].MIME != "application/json+chapters" {
						t.Fatal("chapter declaration changed")
					}
					var chapterDoc, sourceDoc struct {
						Version  string
						Chapters []struct {
							Start float64 `json:"startTime"`
							Title string
							Image string `json:"img"`
						}
					}
					catMust(t, json.Unmarshal(fetch(v.Chapters[0].URL, "application/json+chapters", nil), &chapterDoc))
					catMust(t, json.Unmarshal(chapters, &sourceDoc))
					if chapterDoc.Version != sourceDoc.Version || len(chapterDoc.Chapters) != len(w.ChapterTitles) || len(chapterDoc.Chapters) != len(sourceDoc.Chapters) {
						t.Fatal("chapter order or cardinality changed")
					}
					roles = append(roles, "chapters")
					for i, ch := range chapterDoc.Chapters {
						if ch.Title != w.ChapterTitles[i] || ch.Start != sourceDoc.Chapters[i].Start {
							t.Fatal("chapter semantic association changed")
						}
						if sourceDoc.Chapters[i].Image != "" {
							fetch(ch.Image, "image/jpeg", projections["chapter.png"])
							roles = append(roles, "chapter-image")
						} else if ch.Image != "" {
							t.Fatal("invented chapter image")
						}
					}
				}
				for _, tr := range v.Transcripts {
					if tr.Language != w.CaptionLanguage || tr.Relation != "captions" || tr.MIME != "text/vtt" {
						t.Fatal("caption declaration changed")
					}
					fetch(tr.URL, tr.MIME, captions)
					roles = append(roles, "captions")
				}
				if len(w.Unavailable) != 0 && len(v.Transcripts) != 0 {
					t.Fatal("unavailable transcript advertised")
				}
				if !slices.Equal(roles, w.Resources) {
					t.Fatal("unexpected or unavailable role advertised")
				}
				if w.Title == "Second survey" && (v.Episode != "2" || v.Season != "1" || v.Person.Role != "host" || v.Person.Group != "cast" || v.Person.Name != "Example Presenter") {
					t.Fatal("publisher extension semantics lost")
				}
			}
			if !found {
				t.Fatal("retained episode absent")
			}
		}
		// Independently enumerate local XML URL attributes/text to ensure every
		// emitted resource is covered even if a new extension introduces a URL.
		d := xml.NewDecoder(bytes.NewReader(body))
		seen := map[string]bool{}
		add := func(v string) {
			if suffix, ok := strings.CutPrefix(strings.TrimSpace(v), base); ok && suffix != "/feed.xml" {
				if !paths[suffix] {
					t.Fatal("unverified local XML resource")
				}
				seen[suffix] = true
			}
		}
		for {
			tok, e := d.Token()
			if e == io.EOF {
				break
			}
			catMust(t, e)
			switch v := tok.(type) {
			case xml.StartElement:
				for _, a := range v.Attr {
					add(a.Value)
				}
			case xml.CharData:
				add(string(v))
			}
		}
		if len(paths) != 8 || len(seen) != 7 {
			t.Fatalf("resource inventory mismatch: %d resources, %d directly in XML", len(paths), len(seen))
		}
		list := make([]string, 0, len(paths))
		for suffix := range paths {
			list = append(list, suffix)
		}
		slices.Sort(list)
		if resourcePaths == nil {
			resourcePaths = list
		} else if !slices.Equal(resourcePaths, list) {
			t.Fatal("stable resource identities changed")
		}
	}
	closeGateway := func(g *rssTestGateway) { g.server.Close(); g.delivery.stopAndWait() }
	g := gateway(t, r)
	basic, grant := enable(t, g)
	verify(t, g, basic, grant, true)
	// Publisher disagreement about the archived second survey cannot revoke
	// independent local qualification or authorize repair from the publisher.
	corrected := bytes.Replace(source, []byte("Tue, 10 Nov 2026 10:00:00 +0100"), []byte("Wed, 11 Nov 2026 10:00:00 +0100"), 1)
	if bytes.Equal(corrected, source) {
		t.Fatal("date correction fixture not exercised")
	}
	feed = corrected
	catMust(t, refreshCatalogue(ctx, r, client, podcast, nil))
	second := idByGUID["publisher-survey-2"]
	if _, _, e = loadUpstreamRepairJob(ctx, r.catalogue, podcast, second); !errors.Is(e, errRepairHeld) {
		t.Fatal("disputed publisher authorized repair", e)
	}
	if _, e = nextCatalogueJob(ctx, r.catalogue, podcast); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("disputed archive authorized acquisition", e)
	}
	verify(t, g, basic, grant, true)
	status, n, e := verifyCatalogueEpisode(ctx, r, podcast, second, verificationPassBytes)
	catMust(t, e)
	if status != "verified" || n != int64(len(audio["Second survey"])) {
		t.Fatalf("historical verification: %s (%d bytes)", status, n)
	}
	// Resolve the disagreement without resetting independent file evidence.
	feed = source
	catMust(t, refreshCatalogue(ctx, r, client, podcast, nil))
	verify(t, g, basic, grant, false)
	// Reintroduce the contradiction and carry it through grant changes,
	// withdrawal, process restart, and physical and logical restoration.
	feed = corrected
	catMust(t, refreshCatalogue(ctx, r, client, podcast, nil))
	// Every emitted resource denies an unrelated scope or missing credential,
	// then the old capabilities must stop working after rotation/revocation.
	deny := func(path string, cred rssTestCredential) {
		t.Helper()
		code, _, _ := rssProofExchange(t, g, "GET", path, cred, nil)
		if code != 401 {
			t.Fatalf("resource authorization refusal %d", code)
		}
	}
	for _, suffix := range resourcePaths {
		deny("/archive/"+podcast+suffix, rssTestCredential{})
		deny(rssURLPath(grant, strings.Repeat("f", 32), suffix), rssTestCredential{})
		deny("/archive/"+strings.Repeat("f", 32)+suffix, basic)
	}
	oldBasic := basic
	basic = g.action(t, manage, "rotate", basic.user, 200)
	for _, suffix := range resourcePaths {
		deny("/archive/"+podcast+suffix, oldBasic)
	}
	prior := grant
	grant = issueURLGrant(t, g, podcast, grant.id)
	for _, suffix := range resourcePaths {
		deny(rssURLPath(prior, podcast, suffix), rssTestCredential{})
	}
	verify(t, g, basic, grant, false)
	// Withdraw the first survey without touching the independent source file.
	start := bytes.LastIndex(source, []byte("<item>"))
	end := bytes.LastIndex(source, []byte("</item>")) + len("</item>")
	if start < 0 || end <= start || !bytes.Contains(source[start:end], []byte("publisher-survey-1")) {
		t.Fatal("unexpected independent withdrawal fixture")
	}
	start = bytes.LastIndex(corrected, []byte("<item>"))
	end = bytes.LastIndex(corrected, []byte("</item>")) + len("</item>")
	feed = append(bytes.Clone(corrected[:start]), corrected[end:]...)
	catMust(t, refreshCatalogue(ctx, r, client, podcast, nil))
	assertOriginals(t, r, false)
	verify(t, g, basic, grant, false)
	g.action(t, manage, "revoke", basic.user, 303)
	for _, suffix := range resourcePaths {
		deny("/archive/"+podcast+suffix, basic)
	}
	basic = g.action(t, manage, "create", "", 200)
	g.action(t, manage, "revoke", grant.id, 303)
	for _, suffix := range resourcePaths {
		deny(rssURLPath(grant, podcast, suffix), rssTestCredential{})
	}
	grant = issueURLGrant(t, g, podcast, "")
	closeGateway(g)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	assertOriginals(t, r, false)
	g = gateway(t, r)
	verify(t, g, basic, grant, false)
	closeGateway(g)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("restored-logical-%t", logical), func(t *testing.T) {
			base := t.TempDir()
			dst := cfg
			dst.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
			dst.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), dst.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, logical))
			rest, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			defer rest.Close()
			assertOriginals(t, rest, false)
			restored := gateway(t, rest)
			defer closeGateway(restored)
			for _, suffix := range append(slices.Clone(resourcePaths), "/feed.xml") {
				if code, _, _ := rssProofExchange(t, restored, "GET", "/archive/"+podcast+suffix, basic, nil); code != 401 {
					t.Fatal("restored Basic grant unexpectedly active")
				}
				if code, _, _ := rssProofExchange(t, restored, "GET", rssURLPath(grant, podcast, suffix), rssTestCredential{}, nil); code != 401 {
					t.Fatal("restored URL grant unexpectedly active")
				}
			}
			b, u := enable(t, restored)
			verify(t, restored, b, u, false)
		})
	}
	if upstreamDuringDelivery.Load() != 0 {
		t.Fatal("upstream contacted during delivery")
	}
	t.Logf("complete retained fixture: 2 episodes, 8 local resource roles, 6 retained original companions; publisher requests=%d", requests.Load())
}
