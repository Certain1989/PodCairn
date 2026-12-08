package podcairn

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const roleFeedNamespaces = `<rss xmlns:old="` + legacyITunesNS + `" xmlns:i="` + itunesNS + `" xmlns:pi="` + legacyPodcastNS + `" xmlns:p="` + podcastNamespace + `" xmlns:itunes="urn:synthetic:wrong">`

func TestFeedHistoricalNamespaceRoles(t *testing.T) {
	body := roleFeedNamespaces + `<channel><title>Series</title><old:author>Publisher</old:author><i:author>Publisher</i:author><old:image href="../art/show.png"/><i:image href="https://publisher.example/art/show.png"/><old:summary>Show notes</old:summary><itunes:author>Wrong namespace</itunes:author><item><guid>recording</guid><title>Recording</title><old:duration>00:09:10</old:duration><i:duration>00:09:10</i:duration><old:image href="../art/episode.png"/><old:summary>Episode notes</old:summary><pi:alternateEnclosure type="audio/mpeg"><pi:source uri="audio.mp3"/></pi:alternateEnclosure><pi:transcript url="text.vtt" type="text/vtt" language="en" rel="captions"/><p:transcript url="text.vtt" type="text/vtt" language="en" rel="captions"/><pi:chapters url="chapters.json" type="application/json+chapters"/><itunes:image href="https://wrong.example/cover.png"/></item></channel></rss>`
	f, e := parseFeedScoped([]byte(body), nil, "https://publisher.example/series/feed.xml")
	catMust(t, e)
	if f.Channel.ITunesAuthor != "Publisher" || f.Channel.ITunesImage != "https://publisher.example/art/show.png" || f.Channel.ITunesSummary != "Show notes" || len(f.Channel.Items) != 1 {
		t.Fatal("historical show namespace mapping or duplicate consensus lost")
	}
	item := f.Channel.Items[0]
	if item.Enclosure.URL != "https://publisher.example/series/audio.mp3" || item.ITunesDuration != "00:09:10" || item.ITunesImage.Href != "https://publisher.example/art/episode.png" || item.ITunesSummary != "Episode notes" {
		t.Fatal("historical item namespace mapping lost")
	}
	var ds []companionDeclaration
	catMust(t, json.Unmarshal([]byte(item.CompanionJSON), &ds))
	if len(ds) != 2 || ds[0].Relation != "captions" || ds[0].Language != "en" || ds[0].URL != "https://publisher.example/series/text.vtt" || ds[1].Kind != "chapters" {
		t.Fatal("duplicate transcript or companion role lost")
	}
	for _, v := range []struct{ raw, uri string }{{f.Channel.PublisherMetadata, legacyITunesNS}, {item.PublisherMetadata, legacyITunesNS}, {item.PublisherMetadata, legacyPodcastNS}} {
		if !strings.Contains(v.raw, v.uri) {
			t.Fatal("original namespace URI evidence lost")
		}
	}
}

func TestFeedSingletonRoleConflicts(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		pair := func(a, b string) string {
			if reverse {
				return b + a
			}
			return a + b
		}
		body := roleFeedNamespaces + `<channel>` + pair(`<title>First title</title>`, `<title>Second title</title>`) + pair(`<old:author>First author</old:author>`, `<i:author>Second author</i:author>`) + pair(`<old:image href="https://media.example/first.png"/>`, `<i:image href="https://media.example/second.png"/>`) + `<image><url>https://media.example/one.png</url><url>https://media.example/two.png</url></image>` + pair(`<description>First description</description>`, `<description>Second description</description>`) + `<item><guid>recording</guid><title>Recording</title><enclosure url="https://media.example/audio.mp3"/>` + pair(`<old:duration>1</old:duration>`, `<i:duration>2</i:duration>`) + pair(`<old:summary>First summary</old:summary>`, `<i:summary>Second summary</i:summary>`) + pair(`<old:image href="https://media.example/first-episode.png"/>`, `<i:image href="https://media.example/second-episode.png"/>`) + `<description>Uncontested description</description><i:category text="History"/><old:category text="Science"/></item></channel></rss>`
		f, e := ParseFeed([]byte(body))
		catMust(t, e)
		ch, item := f.Channel, f.Channel.Items[0]
		if ch.Title != "" || ch.ITunesAuthor != "" || ch.ImageURL() != "" || ch.Description != "" || item.ITunesDuration != "" || item.ITunesImage.Href != "" || item.ITunesSummary != "" || item.Description != "Uncontested description" || item.Enclosure.URL != "https://media.example/audio.mp3" {
			t.Fatal("conflicting singleton supplied authority or suppressed unrelated role")
		}
		for _, raw := range []string{ch.PublisherMetadata, item.PublisherMetadata} {
			if !strings.Contains(raw, "First") && !strings.Contains(raw, "first") || !strings.Contains(raw, "Second") && !strings.Contains(raw, "second") {
				t.Fatal("contradictory lexical evidence lost")
			}
		}
	}
}

func TestFeedSingletonRoleArchiveProjection(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const loc = "https://media.example/audio.mp3"
	const source = "https://publisher.example/series.xml"
	body := func(art, duration string) string {
		return roleFeedNamespaces + `<channel><title>Series</title><link xml:base="https://public.example/shows/">series</link><p:funding xml:base="https://public.example/" url="support">Support</p:funding><old:author>Publisher</old:author><i:author>Publisher</i:author><old:category text="History"><i:category text="Ancient History"/></old:category><p:medium>podcast</p:medium><pi:medium>music</pi:medium><item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="` + loc + `"/>` + art + duration + `<description>Ordinary notes</description><pi:person role="host">Presenter</pi:person><p:person role="producer">Producer</p:person><old:episode>7</old:episode><i:episode>7</i:episode></item></channel></rss>`
	}
	ambiguousArt := `<old:image href="https://media.example/first.png"/><i:image href="https://media.example/second.png"/>`
	ambiguousDuration := `<old:duration>1</old:duration><i:duration>2</i:duration>`
	current := body(ambiguousArt, ambiguousDuration)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case source:
			return syntheticResponse(req, []byte(current), "application/rss+xml"), nil
		case loc:
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("ambiguous or unrelated resource fetched")
			return nil, nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_declarations", 0)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	read := func() string {
		t.Helper()
		code, _, b := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
		if code != 200 {
			t.Fatal("archive feed", code)
		}
		return string(b)
	}
	b := read()
	for _, tag := range []string{`<link>https://public.example/shows/series</link>`, `<podcast:funding url="https://public.example/support">Support`, `<itunes:author>Publisher</itunes:author>`, `<itunes:category text="History"><itunes:category text="Ancient History"`, `<podcast:person role="host">Presenter`, `<podcast:person role="producer">Producer`, `<itunes:episode>7</itunes:episode>`, `<description>Ordinary notes</description>`} {
		if strings.Count(b, tag) != 1 {
			t.Fatalf("canonical role missing or repeated: %s", tag)
		}
	}
	for _, bad := range []string{"<itunes:duration>", "<podcast:medium>", "first.png", "second.png", legacyITunesNS, legacyPodcastNS} {
		if strings.Contains(b, bad) {
			t.Fatalf("ambiguous or raw role projected: %s", bad)
		}
	}
	// Correction can establish a new unambiguous role. Prior lexical source
	// material remains owned; no media replacement or episode reallocation.
	current = body(`<old:image href="https://media.example/first.png"/>`, `<old:duration>00:09:10</old:duration>`)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "companion_declarations", 1)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var n int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE podcast_id=? AND episode_id=? AND mime=? AND instr(CAST(body AS TEXT),'second.png')>0`, id, j.id, publisherMetadataMIME).Scan(&n); e != nil {
			return e
		}
		if n != 1 {
			t.Fatal("prior contradictory publisher evidence discarded")
		}
		return nil
	}))
	if !strings.Contains(read(), "<itunes:duration>00:09:10</itunes:duration>") {
		t.Fatal("corrected duration not projected")
	}
	now, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if now.hash != v.hash || now.folder != v.folder || now.name != v.name {
		t.Fatal("original archive identity changed")
	}
	assertUpgradeBytes(t, filepath.Join(media, v.folder, v.name), raw)
}

func TestAlternateDeclarationPrivateFidelity(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	parse := func(label string, prefix string, locator string) *RSSFeed {
		t.Helper()
		body := roleFeedNamespaces + `<channel><title>Example</title><item><guid>recording</guid><title>Recording</title><enclosure url="https://example.invalid/primary.mp3" type="audio/mpeg"/><` + prefix + `:alternateEnclosure type="audio/mpeg" title="` + label + `" bitrate="128000"><` + prefix + `:source uri="` + locator + `"/><` + prefix + `:integrity type="example" value="publisher evidence"/></` + prefix + `:alternateEnclosure></item></channel></rss>`
		f, e := parseFeedScoped([]byte(body), nil, "https://example.invalid/feed")
		catMust(t, e)
		return f
	}
	first := parse("First edition", "p", "https://example.invalid/alternate.mp3")
	second := parse("Second edition", "p", "https://example.invalid/alternate.mp3")
	for _, f := range []*RSSFeed{first, second, parse("Scoped edition", "pi", "alternate.mp3")} {
		item := f.Channel.Items[0]
		if item.Enclosure.URL != "https://example.invalid/primary.mp3" || item.AlternateJSON != first.Channel.Items[0].AlternateJSON {
			t.Fatal("declaration altered acquisition selection")
		}
		var nodes []publisherElement
		catMust(t, json.Unmarshal([]byte(item.PublisherMetadata), &nodes))
		if len(nodes) != 1 || unqualifiedAttribute(nodes[0].Attr, "bitrate") != "128000" || len(nodes[0].Parts) != 2 || nodes[0].Parts[1].Element == nil || nodes[0].Parts[1].Element.Name.Local != "integrity" {
			t.Fatal("declaration semantics lost")
		}
	}
	a, e := acceptedFeedDigest(first, maxFeedContextBytes)
	catMust(t, e)
	b, e := acceptedFeedDigest(second, maxFeedContextBytes)
	catMust(t, e)
	if a == b {
		t.Fatal("metadata-only change compared equal")
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), first))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), second))
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var count int
		e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE mime=? AND body=?`, publisherMetadataMIME, []byte(second.Channel.Items[0].PublisherMetadata)).Scan(&count)
		if e == nil && count != 1 {
			t.Fatal("changed private declaration not retained")
		}
		return e
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
