package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf16"
)

func encodedFeedUTF16(s string, little, bom bool) []byte {
	var order binary.AppendByteOrder = binary.BigEndian
	if little {
		order = binary.LittleEndian
	}
	var b []byte
	if bom {
		b = order.AppendUint16(b, 0xfeff)
	}
	for _, v := range utf16.Encode([]rune(s)) {
		b = order.AppendUint16(b, v)
	}
	return b
}

func TestFeedEncodingCanonical(t *testing.T) {
	const body = `<rss><channel><title>Café</title><item><guid>opaque-é</guid><title>Recording</title><enclosure url="https://media.example/one.mp3"/></item></channel></rss>`
	const wide = `<?xml version="1.0" encoding="UTF-16"?>`
	const cp = `<?xml version="1.0" encoding="windows-1252"?>`
	const latin = `<?xml version="1.0" encoding="ISO-8859-1"?>`
	legacy := []byte(strings.ReplaceAll(body, "é", "\xe9"))
	for _, tc := range []struct {
		name, typ, enc string
		data           []byte
	}{
		{"utf8", "", "utf-8", []byte(body)},
		{"utf8-bom", "application/rss+xml; charset=UTF-8", "utf-8", append([]byte{0xef, 0xbb, 0xbf}, body...)},
		{"le-bom", "", "utf-16le", encodedFeedUTF16(wide+body, true, true)},
		{"be-bom", "text/xml; charset=utf-16", "utf-16be", encodedFeedUTF16(wide+body, false, true)},
		{"le-explicit", "", "utf-16le", encodedFeedUTF16(strings.Replace(wide, "UTF-16", "UTF-16LE", 1)+body, true, false)},
		{"be-explicit", "", "utf-16be", encodedFeedUTF16(strings.Replace(wide, "UTF-16", "UTF-16BE", 1)+body, false, false)},
		{"be-header", "application/rss+xml; charset=UTF-16BE", "utf-16be", encodedFeedUTF16(body, false, false)},
		{"latin-decl", "text/html", "iso-8859-1", append([]byte(latin), legacy...)},
		{"cp-decl", "", "windows-1252", append([]byte(cp), legacy...)},
		{"cp-header", "application/rss+xml; charset=WINDOWS-1252", "windows-1252", legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.typ != "" {
				h.Set("Content-Type", tc.typ)
			}
			before := bytes.Clone(tc.data)
			f, e := parseFeedEncoded(tc.data, h)
			catMust(t, e)
			if f.Channel.Title != "Café" || f.Channel.Items[0].GUID != "opaque-é" || f.encoding.Encoding != tc.enc || !bytes.Equal(before, tc.data) {
				t.Fatal("decoded identity or source input changed")
			}
		})
	}
	f, e := ParseFeed(append([]byte(cp), []byte("<rss><channel><title>\x80</title></channel></rss>")...))
	catMust(t, e)
	if f.Channel.Title != "€" {
		t.Fatal("Windows-1252 was interpreted as Latin-1")
	}
	f, e = ParseFeed(encodedFeedUTF16(`<rss><channel><title>Music 🎵</title></channel></rss>`, false, true))
	catMust(t, e)
	if f.Channel.Title != "Music 🎵" {
		t.Fatal("valid surrogate pair changed")
	}
}

func TestFeedEncodingRejectsContradictions(t *testing.T) {
	const body = `<rss><channel><title>Series</title></channel></rss>`
	const wide = `<?xml version="1.0" encoding="UTF-16"?>`
	const cp = `<?xml version="1.0" encoding="Windows-1252"?>`
	const utf8decl = `<?xml version="1.0" encoding="UTF-8"?>`
	for _, tc := range []struct {
		name, typ string
		data      []byte
	}{
		{"wide-no-bom-generic", "", encodedFeedUTF16(wide+body, true, false)},
		{"wide-no-bom-no-declaration", "", encodedFeedUTF16(body, false, false)},
		{"wrong-endian", "", encodedFeedUTF16(strings.Replace(wide, "UTF-16", "UTF-16BE", 1)+body, true, true)},
		{"wrong-declaration", "", encodedFeedUTF16(utf8decl+body, false, true)},
		{"wrong-header", "text/xml; charset=UTF-16BE", encodedFeedUTF16(wide+body, true, true)},
		{"bom-legacy", "", append([]byte{0xef, 0xbb, 0xbf}, cp+body...)},
		{"header-declaration", "application/rss+xml; charset=iso-8859-1", []byte(cp + body)},
		{"header-only-mislabeled", "text/html; charset=windows-1252", []byte(body)},
		{"odd-byte", "", append(encodedFeedUTF16(body, true, true), 1)},
		{"unpaired-high", "", append(encodedFeedUTF16(body, true, true), 0, 0xd8)},
		{"unpaired-low", "", append(encodedFeedUTF16(body, false, true), 0xdc, 0)},
		{"undefined-cp", "", []byte(cp + strings.Replace(body, "Series", "\x81", 1))},
		{"invalid-utf8", "", []byte(strings.Replace(body, "Series", "\xff", 1))},
		{"control", "", encodedFeedUTF16(strings.Replace(body, "Series", "\x01", 1), true, true)},
		{"wide-dtd", "", encodedFeedUTF16(wide+`<!DOCTYPE rss [<!ENTITY x "unsafe">]>`+body, true, true)},
		{"future-version", "", []byte(`<?xml version="1.9"?>` + body)},
		{"duplicate-decl", "", []byte(utf8decl + utf8decl + body)},
		{"misplaced-decl", "", []byte("<!--comment-->" + utf8decl + body)},
		{"duplicate-encoding", "", []byte(`<?xml version="1.0" encoding="UTF-8" encoding="UTF-8"?>` + body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.typ != "" {
				h.Set("Content-Type", tc.typ)
			}
			if f, e := parseFeedEncoded(tc.data, h); f != nil || !errors.Is(e, errXMLBounds) {
				t.Fatal("malformed or contradictory encoding admitted", e)
			}
		})
	}
	if _, _, e := normalizeFeedXML(bytes.Repeat([]byte{0xe9}, maxFeedSize/2+1), "iso-8859-1", true, maxFeedSize); !errors.Is(e, errBodyLimit) {
		t.Fatal("legacy expansion cap not enforced", e)
	}
	if _, _, e := normalizeFeedXML(append([]byte{0xff, 0xfe}, bytes.Repeat([]byte{0x00, 0x08}, maxFeedSize/3+1)...), "", false, maxFeedSize); !errors.Is(e, errBodyLimit) {
		t.Fatal("UTF-16 expansion cap not enforced", e)
	}
}

func TestFeedExpandedStructure(t *testing.T) {
	for _, raw := range []string{
		`<rss xmlns="urn:not-rss"><channel xmlns=""/></rss>`,
		`<x:rss xmlns:x="urn:not-rss"><channel/></x:rss>`,
		`<rss version="3.0"><channel/></rss>`,
		`<rss version=""><channel/></rss>`,
		`<rss><channel/><item/></rss>`,
		`<rss><channel><item><item/></item></channel></rss>`,
		`<rss><channel><x:element/></channel></rss>`,
		`<rss xmlns:x=""><channel/></rss>`,
		`<rss xmlns:xml="urn:wrong"><channel/></rss>`,
		`<rss xmlns:xmlns="urn:wrong"><channel/></rss>`,
		`<rss xmlns:x="http://www.w3.org/XML/1998/namespace"><channel/></rss>`,
		`<rss xmlns:x="urn:same" xmlns:y="urn:same"><channel x:flag="one" y:flag="two"/></rss>`,
		`<rss><channel><item><enclosure url="https://media.example/a" url="https://media.example/b"/></item></channel></rss>`,
		`<rss><channel flag="one" flag="two"/></rss>`,
		`<rss xmlns:a="urn:same" xmlns:b="urn:same"><channel><a:note></b:note></channel></rss>`,
		`<rss><channel/></rss><rss/>`,
		`<rss><channel><title>&undeclared;</title></channel></rss>`,
	} {
		if f, e := ParseFeed([]byte(raw)); f != nil || !errors.Is(e, errXMLBounds) {
			t.Fatalf("invalid structure admitted: %q: %v", raw, e)
		}
	}
	for _, version := range []string{"", ` version="0.91"`, ` version="0.92"`, ` version="2.0"`} {
		f, e := ParseFeed([]byte(`<?xml-stylesheet href="https://example.invalid/style.xsl"?><rss` + version + ` xmlns:x="urn:extension"><channel><x:other><channel/><item/></x:other><x:item/><item><guid>one</guid><?publisher inert?><enclosure url="https://media.example/one.mp3"/></item></channel></rss><?publisher end?>`))
		catMust(t, e)
		if len(f.Channel.Items) != 1 || f.Channel.Items[0].GUID != "one" {
			t.Fatal("extension or PI became an item")
		}
	}
	// Foreign item elements do not consume the actual RSS item budget.
	// Use direct preflight to avoid imposing a large publisher JSON fixture.
	raw := []byte(`<rss xmlns:x="urn:extension"><channel>` + strings.Repeat(`<x:item/>`, maxFeedItems+1) + `<item/></channel></rss>`)
	catMust(t, validateXML(raw, "rss", "item", maxFeedItems))
	raw = []byte(`<rss><channel>` + strings.Repeat(`<item/>`, maxFeedItems+1) + `</channel></rss>`)
	if e := validateXML(raw, "rss", "item", maxFeedItems); !errors.Is(e, errXMLBounds) {
		t.Fatal("actual item limit bypassed", e)
	}
	raw = []byte(`<rss xmlns:x="urn:extension"><channel>` + strings.Repeat(`<x:i/>`, maxXMLTokens/2) + `</channel></rss>`)
	if e := validateXML(raw, "rss", "item", maxFeedItems); !errors.Is(e, errXMLBounds) {
		t.Fatal("aggregate token limit bypassed", e)
	}
}

func TestFeedNamespaceAttributeAuthority(t *testing.T) {
	const raw = `<rss xmlns:x="urn:extension" xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:c="http://podlove.org/simple-chapters"><channel><i:image x:href="https://media.example/foreign.png"/><item><guid>one</guid><i:image x:href="https://media.example/foreign.png"/><p:alternateEnclosure type="audio/mpeg"><p:source x:uri="https://media.example/foreign.mp3"/></p:alternateEnclosure><c:chapters version="1.2"><c:chapter start="00:00:00.000" title="Opening" x:image="https://media.example/foreign.png" x:href="https://media.example/foreign"/></c:chapters></item><item><guid>two</guid><p:alternateEnclosure x:type="audio/mpeg"><p:source uri="https://media.example/foreign.mp3"/></p:alternateEnclosure></item></channel></rss>`
	f, e := ParseFeed([]byte(raw))
	catMust(t, e)
	if f.Channel.ITunesImage != "" || f.Channel.Items[0].ITunesImage.Href != "" || f.Channel.Items[0].Enclosure.URL != "" || f.Channel.Items[1].Enclosure.URL != "" {
		t.Fatal("foreign attribute gained acquisition authority")
	}
	var ds []companionDeclaration
	catMust(t, json.Unmarshal([]byte(f.Channel.Items[0].CompanionJSON), &ds))
	if len(ds) != 1 {
		t.Fatal("inline chapter declaration lost")
	}
	doc, e := parseSimpleChapterSource([]byte(ds[0].Inline))
	catMust(t, e)
	if len(doc.Chapters) != 1 || doc.Chapters[0].Title != "Opening" || doc.Chapters[0].Image != "" || doc.Chapters[0].URL != "" {
		t.Fatal("foreign chapter attribute gained presentation authority")
	}
	// Explicit core attributes win independently of extension attribute order.
	positive := strings.Replace(raw, `x:uri="https://media.example/foreign.mp3"`, `uri="https://media.example/one.mp3" x:uri="https://media.example/foreign.mp3"`, 1)
	f, e = ParseFeed([]byte(positive))
	catMust(t, e)
	if f.Channel.Items[0].Enclosure.URL != "https://media.example/one.mp3" {
		t.Fatal("core source lost")
	}
}

func TestFeedEncodingCatalogueLifecycle(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	const body = `<rss><channel><title>Café</title><item><guid>opaque-é</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/one.mp3"/></item></channel></rss>`
	data := encodedFeedUTF16(`<?xml version="1.0" encoding="UTF-16"?>`+body, true, true)
	typ := "application/rss+xml; charset=UTF-16"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, data, typ), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
	catMust(t, e)
	job, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	checkGUID := func(r *archiveRoots) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var guid string
			if e := q.QueryRowContext(ctx, `SELECT guid FROM episodes WHERE podcast_id=? AND episode_id=?`, id, job.id).Scan(&guid); e != nil {
				return e
			}
			if guid != "opaque-é" {
				t.Fatal("wrong publisher identity")
			}
			return nil
		}))
	}
	checkGUID(r)
	typ = "application/rss+xml; charset=UTF-8"
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errXMLBounds) {
		t.Fatal("contradictory refresh admitted", e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	data = []byte(body)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	next, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if next.id != job.id {
		t.Fatal("encoding correction changed episode identity")
	}
	checkGUID(r)
	catalogueCount(t, r.catalogue, "episodes", 1)
}
