package podcairn

import (
	"bytes"
	"context"
	"database/sql"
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
		{"04 Dec 2026 01:00 CET", ""},
		{"04 Dec 2026 01:00 A", ""},
		{"04 Dec 2026 01:00", ""},
		{"04 Dec 2026 01:00 +2400", ""},
		{"04 Dec 2026 01:00 +0060", ""},
		{"2026-12-04T01:00:00+24:00", ""},
		{"2026-12-04T01:00:00+00:60", ""},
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
	ctx := context.Background()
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
