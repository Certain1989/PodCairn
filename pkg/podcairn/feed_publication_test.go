package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPublicationDateDeterministicZones(t *testing.T) {
	cases := []struct{ input, utc string }{
		{"Thu, 03 Dec 2026 20:00:00 EST", "2026-12-04T01:00:00Z"},
		{"Thu, 03 Dec 2026 20:00:00 -0500", "2026-12-04T01:00:00Z"},
		{"03 Dec 26 20:00 -0500", "2026-12-04T01:00:00Z"},
		{"Thu, 3 Dec 2026 20:00 EDT", "2026-12-04T00:00:00Z"},
		{"04 Dec 50 01:00 GMT", "1950-12-04T01:00:00Z"},
		{"04 Dec 49 01:00 UT", "2049-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 UTC", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 +0000 (UTC)", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00:00.123456789 +0000", "2026-12-04T01:00:00.123456789Z"},
		{"2026-12-03T20:00:00-05:00", "2026-12-04T01:00:00Z"},
		{"2026-12-04 01:00:00", "2026-12-04T01:00:00Z"},
		{"Thursday, 03 December 2026 20:00:00.123456789 -05:00", "2026-12-04T01:00:00.123456789Z"},
		{"3 Sept 2026 20:00 +02:00", "2026-09-03T18:00:00Z"},
		{"2026-12-03T20:00:00.123456789-0500", "2026-12-04T01:00:00.123456789Z"},
		{"2026-12-03 20:00:00-05:00", "2026-12-04T01:00:00Z"},
		{"2099-12-04T01:00:00Z", "2099-12-04T01:00:00Z"},
		{"Fri, 03 Dec 2026 20:00:00 -0500", "2026-12-04T01:00:00Z"},
		{"Thu, 03 Dec 2026 20:00:00.1234567890 -0500", ""},
		{"2026-12-04T01:00:00.1234567890Z", ""},
		{"2026-12-04T01:00:00", "2026-12-04T01:00:00Z"},
		{"2026-12-04", "2026-12-04T00:00:00Z"},
		{"2026-12-04T01:00:00Z trailing", ""},
		{"04 Dec 2026 01:00 +00:60", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 +24:00", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 CET", "2026-12-04T00:00:00Z"},
		{"04 Dec 2026 01:00 A", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 +2400", "2026-12-04T01:00:00Z"},
		{"04 Dec 2026 01:00 +0060", "2026-12-04T01:00:00Z"},
		{"2026-12-04T01:00:00+24:00", "2026-12-04T01:00:00Z"},
		{"2026-12-04T01:00:00+00:60", "2026-12-04T01:00:00Z"},
		{"Mo, 05 Jan 2026 10:00:00 +0100", "2026-01-05T09:00:00Z"},
		{"Thurs, 03 Dec 2026 20:00:00 CEST", "2026-12-03T18:00:00Z"},
		{"Do., 3 Sept. 2026 20:00 AEST", "2026-09-03T10:00:00Z"},
		{"Mon,05 Jan 2026 10:00:00 BST", "2026-01-05T09:00:00Z"},
		{"Mon, 05 Jan 2026", "2026-01-05T00:00:00Z"},
		{"05-Jan-2026 10:00 IST", "2026-01-05T10:00:00Z"},
		{"2026-01-05 10:00 +0100", "2026-01-05T09:00:00Z"},
		{"2026-01-05T10:00Z", "2026-01-05T10:00:00Z"},
		{"2026-02-31", ""},
		{"2026-01-05T25:00:00Z", ""},
		{"05 Foo 2026 01:00 +0000", ""},
		{"yesterday", ""},
		{"31 Feb 2026 01:00 +0000", ""},
	}
	for _, c := range cases {
		t.Run(c.input, func(t *testing.T) {
			got := ParsePubDate(c.input)
			if c.utc == "" {
				if !got.IsZero() {
					t.Fatalf("unexpected instant %s", got)
				}
				return
			}
			want, err := time.Parse(time.RFC3339Nano, c.utc)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(want) || got.Location() != time.UTC {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestPublicationDateAcquisitionCutoff(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	cutoff := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET download_after=?`, cutoff.UnixMilli())
		return e
	}))
	dates := []struct {
		date, phase string
		offset      time.Duration
	}{
		{"Thu, 03 Dec 2026 20:00:00 EST", "pending", time.Hour},
		{"Thu, 03 Dec 2026 20:00:00 -0500", "pending", time.Hour},
		{"03 Dec 26 19:00 -0500", "pending", 0},
		{"Thu, 03 Dec 2026 18:59:59 EST", "skipped", -time.Second},
		{"Thursday, 03 December 2026 19:00 -05:00", "pending", 0},
	}
	var items []RSSItem
	for i, v := range dates {
		guid := string(rune('a' + i))
		items = append(items, sampleItem(guid, "Synthetic episode", v.date, "https://example.invalid/"+guid+".mp3"))
	}
	catMust(t, mergeCatalogueFeed(ctx, c, testPodcastID, testCatalogueFeedScope(0), feedWith(items...)))
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		for i, v := range dates {
			var phase string
			var ms int64
			if e := q.QueryRowContext(ctx, `SELECT phase,published FROM episodes WHERE podcast_id=? AND guid=?`, testPodcastID, items[i].GUID).Scan(&phase, &ms); e != nil {
				return e
			}
			if phase != v.phase || ms != cutoff.Add(v.offset).UnixMilli() {
				t.Fatalf("%q: phase=%s time=%s", v.date, phase, time.UnixMilli(ms).UTC())
			}
		}
		return nil
	}))
}

func TestXMLDeclarationPreservesPublisherContent(t *testing.T) {
	literal := `Literal sample: <?xml version="1.1" encoding="UTF-8"?>`
	escaped := strings.ReplaceAll(strings.ReplaceAll(literal, "&", "&amp;"), "<", "&lt;")
	body := `<rss version="2.0"><channel><title>Synthetic</title><description><![CDATA[` + literal + `]]></description><item><title>Example</title><guid>example</guid><description>` + escaped + `</description><enclosure url="https://example.invalid/audio.mp3"/></item></channel></rss>`
	for _, prefix := range []string{"", `<?xml version="1.0"?>`, `<?xml version="1.1" encoding="UTF-8"?>`, "\xef\xbb\xbf<?xml\tversion = '1.1' encoding='UTF-8'?>", "\xef\xbb\xbf"} {
		t.Run(prefix, func(t *testing.T) {
			data := []byte(prefix + body)
			original := bytes.Clone(data)
			f, e := ParseFeed(data)
			catMust(t, e)
			if f.Channel.Description != literal || f.Channel.Items[0].Description != literal {
				t.Fatalf("publisher content changed: %q, %q", f.Channel.Description, f.Channel.Items[0].Description)
			}
			if !bytes.Equal(data, original) {
				t.Fatal("caller input changed")
			}
		})
	}
	raw := []byte(`<!-- <?xml version="1.1"?> --><rss><channel/></rss>`)
	if !bytes.Equal(sanitizeXML(raw), raw) {
		t.Fatal("rewrote a comment")
	}
}

func TestPublicationDateProvenanceAndCorrection(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	const canonical = "2026-01-05T10:00:00.123456789Z"
	const equivalent = "Monday, 05 January 2026 11:00:00.123456789 +01:00"
	const dcDate = "2030-01-01T00:00:00Z"
	feed := func(date, extra string) *RSSFeed {
		f, e := ParseFeed([]byte(`<rss xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Example</title><item><guid>known</guid><title>Recording</title><dc:date>` + dcDate + `</dc:date><pubDate>` + date + `</pubDate><enclosure url="https://example.invalid/known.mp3"/></item><item><guid>undated</guid><title>Undated</title><dc:date>` + dcDate + `</dc:date><dc:date>2031-01-01</dc:date><enclosure url="https://example.invalid/undated.mp3"/></item><item><title>No GUID</title><dc:date>` + dcDate + `</dc:date><enclosure url="https://example.invalid/unknown.mp3"/></item>` + extra + `</channel></rss>`))
		catMust(t, e)
		return f
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed(canonical, "")))
	catalogueCount(t, r.catalogue, "episodes", 2)
	var id string
	want, e := time.Parse(time.RFC3339Nano, canonical)
	catMust(t, e)
	check := func(q *sql.Conn) error {
		var gotID string
		var first, current publicationDate
		if e := q.QueryRowContext(ctx, `SELECT episode_id,first_published,first_published_subms,published,published_subms FROM episodes WHERE podcast_id=? AND guid='known'`, testPodcastID).Scan(&gotID, &first.ms, &first.subms, &current.ms, &current.subms); e != nil {
			return e
		}
		if id != "" && gotID != id || !first.Time().Equal(want) || !current.Time().Equal(want) {
			t.Fatal("publication identity or precision changed")
		}
		id = gotID
		var d sql.NullInt64
		if e := q.QueryRowContext(ctx, `SELECT first_published FROM episodes WHERE podcast_id=? AND guid='undated'`, testPodcastID).Scan(&d); e != nil {
			return e
		}
		if d.Valid {
			t.Fatal("DC-only date supplied publication identity")
		}
		var raw []byte
		if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=1`, testPodcastID).Scan(&raw); e != nil {
			return e
		}
		var item RSSItem
		if e := json.Unmarshal(raw, &item); e != nil {
			return e
		}
		if item.PubDate != "" || !strings.Contains(item.PublisherMetadata, dcDate) || !strings.Contains(item.PublisherMetadata, "2031-01-01") {
			t.Fatal("private DC evidence lost or reinterpreted")
		}
		return nil
	}
	catMust(t, r.catalogue.read(ctx, check))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feed(equivalent, `<item><guid>older</guid><title>Older</title><pubDate>4 January 2026 10:00 +00:00</pubDate><enclosure url="https://example.invalid/older.mp3"/></item>`)))
	catalogueCount(t, r.catalogue, "episodes", 3)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		if e := check(q); e != nil {
			return e
		}
		var backfill bool
		if e := q.QueryRowContext(ctx, `SELECT backfill FROM episodes WHERE podcast_id=? AND guid='older'`, testPodcastID).Scan(&backfill); e != nil {
			return e
		}
		if !backfill {
			t.Fatal("unambiguous historical date not treated as backfill")
		}
		return nil
	}))
}

// A declaration that had to be interpreted stays in the private metadata; an
// ordinary one is fully represented by its instant.
func TestInterpretedPublicationDateIsRetained(t *testing.T) {
	for date, retained := range map[string]bool{
		"Mon, 05 Jan 2026 10:00:00 +0100": false, "2026-01-05T10:00:00Z": false, "": false,
		"Tue, 05 Jan 2026 10:00:00 +0100": true, "Mo, 05 Jan 2026 10:00:00 +0100": true, "Mon, 05 Jan 2026 10:00:00 IST": true, "05 Jan 2026": true, "not a date": true,
	} {
		f, e := ParseFeed([]byte(`<rss><channel><title>Example</title><item><guid>g</guid><title>Recording</title><pubDate>` + date + `</pubDate><enclosure url="https://example.invalid/a.mp3"/></item></channel></rss>`))
		catMust(t, e)
		if got := strings.Contains(f.Channel.Items[0].PublisherMetadata, date) && date != ""; got != retained {
			t.Errorf("%q: retained %v", date, got)
		}
	}
}
