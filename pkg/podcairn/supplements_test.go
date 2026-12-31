package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/xml"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const supplementShow = `<podcast:person img="https://files.invalid/ann.png" href="https://ann.example/">Ann</podcast:person>
<podcast:person>Bob</podcast:person>
<podcast:image href="https://files.invalid/banner.png?w=1" alt="A &quot;wide&quot; banner" aspect-ratio="16/9" purpose="banner social" width="1600"/>
<podcast:image href="https://files.invalid/loop.mp4" type="video/mp4"/>
<podcast:trailer pubdate="Thu, 01 Apr 2021 08:00:00 GMT" url="https://files.invalid/trailer.mp3" length="5" type="audio/mp3" season="2">Season two</podcast:trailer>
<podcast:trailer pubdate="Thu, 01 Apr 2021 08:00:00 GMT" url="https://files.invalid/trailer.mp4" type="video/mp4">Moving</podcast:trailer>`

const supplementItem = `<podcast:person role="guest" img="https://files.invalid/ann.png">Ann</podcast:person>
<podcast:image href="https://files.invalid/chapter.png"/>
<podcast:alternateEnclosure type="audio/mpeg" title="Same"><podcast:source uri="https://media.invalid/audio/1"/></podcast:alternateEnclosure>
<podcast:alternateEnclosure type="audio/mpeg" lang="de" title="Deutsch" bitrate="64000" default="maybe"><podcast:source uri="ipfs://synthetic"/><podcast:source uri="https://files.invalid/de.mp3"/></podcast:alternateEnclosure>
<podcast:alternateEnclosure type="video/mp4" height="720"><podcast:source uri="https://files.invalid/film.mp4"/></podcast:alternateEnclosure>`

func supplementFeed(t *testing.T, show, item string) []byte {
	t.Helper()
	raw := string(nativeTestFeed(1))
	raw = strings.Replace(raw, "<rss", `<rss xmlns:podcast="`+podcastNamespace+`"`, 1)
	raw = strings.Replace(raw, "<item>", show+"<item>", 1)
	raw = strings.Replace(raw, "</item>", item+"</item>", 1)
	if !strings.Contains(raw, "podcast:") {
		t.Fatal("feed fixture changed")
	}
	return []byte(raw)
}

func TestPublisherSupplementSelection(t *testing.T) {
	feed, e := parseFeedScoped(supplementFeed(t, supplementShow, supplementItem), nil, "https://media.invalid/feed")
	catMust(t, e)
	places := func(raw string, show bool, enclosure string) (out []string) {
		found, e := publisherSupplements(raw, "https://media.invalid/feed", show, enclosure)
		catMust(t, e)
		for _, v := range found {
			out = append(out, v.role+" "+v.locator)
		}
		return
	}
	if got := places(feed.Channel.PublisherMetadata, true, ""); !slices.Equal(got, []string{"person https://files.invalid/ann.png", "image https://files.invalid/banner.png?w=1", "trailer https://files.invalid/trailer.mp3"}) {
		t.Fatal(got)
	}
	item := feed.Channel.Items[0]
	if got := places(item.PublisherMetadata, false, "https://media.invalid/audio/1"); !slices.Equal(got, []string{"person https://files.invalid/ann.png", "image https://files.invalid/chapter.png", "alternate https://files.invalid/de.mp3"}) {
		t.Fatal(got)
	}
}

func TestSupplementsAreArchivedAndDelivered(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	episode := readSemanticFixture(t, "media/plain.mp3")
	trailer, german := taggedMP3(t, "Trailer"), taggedMP3(t, "Deutsche Fassung")
	raster := readPNGFixture(t)
	calls := map[string]int{}
	feed := supplementFeed(t, supplementShow, supplementItem)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls[req.URL.Host+req.URL.Path]++
		switch req.URL.Host + req.URL.Path {
		case "media.invalid/feed":
			return syntheticResponse(req, feed, "application/rss+xml"), nil
		case "files.invalid/trailer.mp3":
			return syntheticResponse(req, trailer, "audio/mpeg"), nil
		case "files.invalid/de.mp3":
			return syntheticResponse(req, german, "audio/mpeg"), nil
		case "files.invalid/ann.png", "files.invalid/banner.png", "files.invalid/chapter.png":
			return syntheticResponse(req, raster, "image/png"), nil
		}
		if strings.HasSuffix(req.URL.Path, ".jpg") || strings.HasSuffix(req.URL.Path, ".png") {
			return syntheticResponse(req, raster, "image/png"), nil
		}
		if req.URL.Host == "media.invalid" {
			return syntheticResponse(req, episode, "audio/mpeg"), nil
		}
		t.Errorf("unexpected request for %s", req.URL)
		return nil, http.ErrNotSupported
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	acquire := func() {
		t.Helper()
		for range 12 {
			done, e := acquireCompanion(ctx, r, client, id, newPassBudget())
			catMust(t, e)
			if done {
				return
			}
		}
		t.Fatal("companions did not finish")
	}
	acquire()
	if calls["files.invalid/ann.png"] != 1 || calls["files.invalid/trailer.mp3"] != 1 || calls["files.invalid/de.mp3"] != 0 {
		t.Fatal("requests", calls)
	}

	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	type person struct {
		Name string `xml:",chardata"`
		Img  string `xml:"img,attr"`
	}
	type picture struct {
		Href  string `xml:"href,attr"`
		Alt   string `xml:"alt,attr"`
		Ratio string `xml:"aspect-ratio,attr"`
	}
	type clip struct {
		URL    string `xml:"url,attr"`
		Type   string `xml:"type,attr"`
		Length int    `xml:"length,attr"`
		Season string `xml:"season,attr"`
		Title  string `xml:",chardata"`
	}
	type version struct {
		Type   string `xml:"type,attr"`
		Lang   string `xml:"lang,attr"`
		Title  string `xml:"title,attr"`
		Length int    `xml:"length,attr"`
		Source struct {
			URI string `xml:"uri,attr"`
		} `xml:"source"`
	}
	var doc struct {
		Channel struct {
			People   []person  `xml:"https://podcastindex.org/namespace/1.0 person"`
			Images   []picture `xml:"https://podcastindex.org/namespace/1.0 image"`
			Trailers []clip    `xml:"https://podcastindex.org/namespace/1.0 trailer"`
			Item     struct {
				People   []person  `xml:"https://podcastindex.org/namespace/1.0 person"`
				Images   []picture `xml:"https://podcastindex.org/namespace/1.0 image"`
				Versions []version `xml:"https://podcastindex.org/namespace/1.0 alternateEnclosure"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	read := func() {
		t.Helper()
		doc.Channel.People, doc.Channel.Images, doc.Channel.Trailers = nil, nil, nil
		doc.Channel.Item.People, doc.Channel.Item.Images, doc.Channel.Item.Versions = nil, nil, nil
		code, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
		if code != 200 {
			t.Fatal("feed", code, string(body))
		}
		if strings.Contains(string(body), "files.invalid") || strings.Contains(string(body), "person-photo") {
			t.Fatal("publisher address or internal name delivered")
		}
		catMust(t, xml.Unmarshal(body, &doc))
	}
	fetch := func(address string, headers http.Header) (int, http.Header, []byte) {
		t.Helper()
		_, path, ok := strings.Cut(address, g.server.URL)
		if !ok {
			t.Fatal("address outside the archive: " + address)
		}
		return g.exchange(t, "GET", path, cred, headers, nil)
	}
	read()
	ch := doc.Channel
	if len(ch.People) != 2 || ch.People[0].Img == "" || ch.People[1].Img != "" || len(ch.Item.People) != 1 || ch.Item.People[0].Img != ch.People[0].Img {
		t.Fatalf("people %+v %+v", ch.People, ch.Item.People)
	}
	if len(ch.Images) != 1 || ch.Images[0].Alt != `A "wide" banner` || ch.Images[0].Ratio != "16/9" || len(ch.Item.Images) != 1 {
		t.Fatalf("images %+v %+v", ch.Images, ch.Item.Images)
	}
	if len(ch.Trailers) != 1 || ch.Trailers[0].Title != "Season two" || ch.Trailers[0].Season != "2" || ch.Trailers[0].Type != "audio/mpeg" || ch.Trailers[0].Length != len(trailer) || len(ch.Item.Versions) != 0 {
		t.Fatalf("trailers %+v versions %+v", ch.Trailers, ch.Item.Versions)
	}
	if code, h, body := fetch(ch.People[0].Img, nil); code != 200 || h.Get("Content-Type") != "image/jpeg" || len(body) == 0 {
		t.Fatal("photo", code)
	}
	if code, h, body := fetch(ch.Trailers[0].URL, http.Header{"Range": {"bytes=10-19"}}); code != 206 || h.Get("Content-Type") != "audio/mpeg" || string(body) != string(trailer[10:20]) {
		t.Fatal("trailer range", code)
	}

	// If a verification can't read the trailer, it is read again before a feed
	// lists it, although its file is as it was when it was archived.
	asset := ch.Trailers[0].URL[strings.LastIndex(ch.Trailers[0].URL, "/")+1:]
	file, e := filepath.EvalSymlinks(filepath.Join(anchorDir(r.private), protectedFolder(id), companionFilename(asset)))
	catMust(t, e)
	listed := func(lost bool) bool {
		t.Helper()
		meta, e := loadCatalogueMeta(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return r.catalogue.classify(ctx, q, id, &meta) }))
		n := 0
		work, _ := g.delivery.withFeedChecks(ctx, id, &meta, archiveProofContext(&meta), 0)
		if lost {
			work = losesFile{work, file, &n}
		}
		_, withheld, e := g.delivery.companionRecordingAllowed(work, id, asset, &meta, archiveProofContext(&meta))
		catMust(t, e)
		if lost && n == 0 || withheld != nil && !unseen(withheld) {
			t.Fatal("trailer", n, withheld)
		}
		return withheld == nil
	}
	if !listed(false) {
		t.Fatal("trailer not listed")
	}
	n := 0
	if status, _, e := verifyCompanion(losesFile{ctx, file, &n}, r, id, asset, maxRetainedCompanionBytes); e != nil || status != "unreadable" {
		t.Fatal(status, e)
	}
	if item, e := g.delivery.companionRecording(ctx, id, asset, nil, ""); e != nil || item.stamp != "" {
		t.Fatal("the state when it was archived still counts", e)
	}
	if listed(true) || !listed(false) {
		t.Fatal("trailer listed without a read, or not after one")
	}
	if status, _, e := verifyCompanion(ctx, r, id, asset, maxRetainedCompanionBytes); e != nil || status != "verified" {
		t.Fatal(status, e)
	}

	// Other versions are a choice; making it needs no new feed.
	set := func(on bool) {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, setExtraAudio(ctx, r.catalogue, bulkTarget{ID: id, Generation: m.Generation, Source: m.SourceGeneration}, on))
	}
	set(true)
	set(false)
	acquire()
	if calls["files.invalid/de.mp3"] != 0 {
		t.Fatal("version fetched after the choice was withdrawn")
	}
	set(true)
	acquire()
	set(false)
	// The next feed keeps the archived version and drops withdrawn material.
	feed = supplementFeed(t, strings.Replace(supplementShow, "podcast:trailer", "podcast:other", 2), supplementItem)
	feed = []byte(strings.ReplaceAll(string(feed), "</podcast:trailer>", "</podcast:other>"))
	feed = []byte(strings.ReplaceAll(string(feed), "<podcast:trailer", "<podcast:other"))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	acquire()
	read()
	ch = doc.Channel
	if len(ch.Item.Versions) != 1 || ch.Item.Versions[0].Lang != "de" || ch.Item.Versions[0].Title != "Deutsch" || ch.Item.Versions[0].Length != len(german) || len(ch.Trailers) != 0 {
		t.Fatalf("versions %+v trailers %+v", ch.Item.Versions, ch.Trailers)
	}
	if code, _, body := fetch(ch.Item.Versions[0].Source.URI, nil); code != 200 || string(body) != string(german) {
		t.Fatal("version", code)
	}
	if calls["files.invalid/de.mp3"] != 1 || calls["files.invalid/trailer.mp3"] != 1 {
		t.Fatal("recordings fetched again", calls)
	}
	var kept int
	var format string
	var archived, length int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*),min(format),min(archived_at),min(duration) FROM companion_audio`).Scan(&kept, &format, &archived, &length)
	}))
	if kept != 2 || format != "mp3" || archived == 0 || length == 0 {
		t.Fatal("recorded audio facts", kept, format, archived, length)
	}
	// A private value in the tags withholds only that recording.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return retainPrivateLocators(ctx, tx, id, map[string]bool{"https://media.invalid/x?token=Fassung": true, "https://media.invalid/x?token=Deutsche%20Fassung": true})
	}))
	read()
	if len(doc.Channel.Item.Versions) != 0 {
		t.Fatal("version with a private value delivered")
	}
	if code, _, _ := fetch(ch.Item.Versions[0].Source.URI, nil); code != 404 {
		t.Fatal("withheld version served", code)
	}
	catMust(t, r.catalogue.validate(ctx, false))
}

func readPNGFixture(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	catMust(t, png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 16, 9))))
	return b.Bytes()
}

func TestOtherVersionsSetting(t *testing.T) {
	app, id := nativeManagementApp(t, strings.Replace(strings.Replace(nativeManagementFeed, "<rss>", `<rss xmlns:podcast="`+podcastNamespace+`">`, 1), "</item>", supplementItem+"</item>", 1))
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	page := func() string {
		r := protectedRequest("GET", "/podcasts/"+publicID(id), nil)
		r.AddCookie(s.cookie)
		return request(h, r).Body.String()
	}
	if b := page(); !strings.Contains(b, "Other languages and cuts<span>Not archived</span>") {
		t.Fatal("choice not offered")
	}
	path := "/podcasts/" + publicID(id) + "/other-versions"
	for value, want := range map[string]int{"": 400, "maybe": 400, "yes": 303} {
		if w := request(h, postRequest(path, s, currentPauseForm(t, app.Roots.catalogue, id, url.Values{"other_versions": {value}}))); w.Code != want {
			t.Fatalf("%q: %d", value, w.Code)
		}
	}
	if b := page(); !strings.Contains(b, "Other languages and cuts<span>Archived too</span>") {
		t.Fatal("choice not shown")
	}
}
