package podcairn

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestEquivalentStandardEnclosureEvidence(t *testing.T) {
	const loc = "https://media.example/recording.mp3?edition=1"
	tag := func(length, typ string) string {
		return `<enclosure url="` + loc + `" length="` + length + `" type="` + typ + `"/>`
	}
	wrap := func(s string) []byte {
		return []byte(`<rss xmlns:x="urn:example"><channel><item><guid>recording</guid>` + s + `</item></channel></rss>`)
	}
	for _, tc := range []struct {
		name, one, two, typ string
		length              int64
		valid               bool
	}{
		{"same-number", tag("42", "audio/mpeg"), tag(" 42 ", "audio/mpeg"), "audio/mpeg", 42, true},
		{"disagree", tag("42", "audio/mpeg"), tag("43", "audio/flac"), "", 0, false},
		{"malformed", tag("42", "audio/mpeg"), tag("broken", "audio/mpeg"), "audio/mpeg", 0, false},
		{"zero-and-missing", tag("0", "audio/mpeg"), `<enclosure url="` + loc + `"/>`, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]string{{tc.one, tc.two}, {tc.two, tc.one}} {
				f, e := ParseFeed(wrap(order[0] + order[1]))
				catMust(t, e)
				item := f.Channel.Items[0]
				n, valid, e := itemAdvisoryLength(item)
				catMust(t, e)
				if n != tc.length || valid != tc.valid || item.Enclosure.Type != tc.typ || item.Enclosure.URL != loc {
					t.Fatal("arbitrary advisory authority")
				}
				var ds []RSSEnclosure
				catMust(t, json.Unmarshal([]byte(item.StandardEnclosuresJSON), &ds))
				if len(ds) != 2 || ds[0] == ds[1] {
					t.Fatal("raw declarations lost")
				}
				for i, raw := range order {
					single, e := ParseFeed(wrap(raw))
					catMust(t, e)
					if single.Channel.Items[0].Enclosure != ds[i] {
						t.Fatal("raw declaration changed")
					}
				}
				ep, e := observe(item)
				catMust(t, e)
				if ep.EnclosureLength != tc.length {
					t.Fatal("incorrect length")
				}
			}
		})
	}
	// Distinct declarations select the first as the primary edition and
	// keep every raw declaration; an unusable first one is never replaced.
	for _, raw := range []string{
		tag("42", "audio/mpeg") + strings.Replace(tag("42", "audio/mpeg"), "edition=1", "edition=2", 1),
		tag("42", "audio/mpeg") + `<enclosure/>`,
	} {
		f, e := ParseFeed(wrap(raw))
		catMust(t, e)
		item := f.Channel.Items[0]
		if item.Enclosure.URL != loc || item.Enclosure.Length != "42" || item.StandardEnclosuresJSON == "" {
			t.Fatalf("primary enclosure %+v", item.Enclosure)
		}
		if n, ok, e := itemAdvisoryLength(item); e != nil || !ok || n != 42 {
			t.Fatal("primary advisory length", n, ok, e)
		}
	}
	for _, raw := range []string{
		`<enclosure url="one.mp3" length="42"/><enclosure url="one.mp3" length="43"/>`,
		`<enclosure/>` + tag("42", "audio/mpeg"),
	} {
		if _, e := ParseFeed(wrap(raw)); !errors.Is(e, errAmbiguousEnclosure) {
			t.Fatal("unusable primary enclosure admitted", e)
		}
	}
	if _, e := ParseFeed(wrap(`<enclosure url="` + loc + `" url="https://media.example/another.mp3"/>`)); !errors.Is(e, errXMLBounds) {
		t.Fatal("duplicate acquisition attribute admitted", e)
	}
	f, e := ParseFeed(wrap(`<enclosure x:url="https://media.example/another.mp3" url="` + loc + `"/>`))
	catMust(t, e)
	if f.Channel.Items[0].Enclosure.URL != loc {
		t.Fatal("extension supplied authority")
	}
	var excess strings.Builder
	for i := 0; i <= maxStandardEnclosureDeclarations; i++ {
		excess.WriteString(tag(strconv.Itoa(i), "audio/mpeg"))
	}
	if _, e = ParseFeed(wrap(excess.String())); !errors.Is(e, errXMLBounds) {
		t.Fatal("variant bound bypass", e)
	}
}

func TestEquivalentStandardEnclosureScale(t *testing.T) {
	for _, n := range []int{1, 1000, 10000} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			var b strings.Builder
			b.WriteString(`<rss><channel><title>Series</title>`)
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, `<item><guid>recording-%d</guid><title>Recording</title><enclosure url="https://media.example/%d.mp3" length="42"/>`, i, i)
				if i%2 == 0 {
					fmt.Fprintf(&b, `<enclosure url="https://media.example/%d.mp3" length="broken"/>`, i)
				}
				b.WriteString(`</item>`)
			}
			b.WriteString(`</channel></rss>`)
			f, e := ParseFeed([]byte(b.String()))
			catMust(t, e)
			groups, order, _, e := validatedFeedObservations(f)
			catMust(t, e)
			if len(groups) != n || len(order) != n {
				t.Fatal("mixed feed starved")
			}
			for i, key := range order {
				vs := groups[key]
				want := int64(42)
				if i%2 == 0 {
					want = 0
				}
				if len(vs) != 1 || vs[0].ep.EnclosureLength != want {
					t.Fatal("wrong authority")
				}
			}
		})
	}
}

func TestEquivalentStandardEnclosureArchiveLifecycle(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const loc = "https://media.example/recording.mp3?edition=1"
	tag := func(url, length, typ string) string {
		return `<enclosure url="` + url + `" length="` + length + `" type="` + typ + `"/>`
	}
	body := func(enc string) string {
		return `<rss><channel><title>Series</title><item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>` + enc + `</item><item><guid>other</guid><title>Other</title><enclosure url="https://media.example/other.mp3"/></item></channel></rss>`
	}
	one := tag(loc, strconv.Itoa(len(raw)), "audio/mpeg")
	feed := body(one)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if j.ep.EnclosureURL != loc {
		t.Fatal("fixture ordering")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	check := func(r *archiveRoots, repeated bool) {
		t.Helper()
		catalogueCount(t, r.catalogue, "episodes", 2)
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var length int64
			if e := q.QueryRowContext(ctx, `SELECT advisory_length FROM episodes WHERE episode_id=?`, j.id).Scan(&length); e != nil {
				return e
			}
			if length != int64(len(raw)) {
				t.Fatal("prior positive witness erased")
			}
			var data []byte
			if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=0`, id).Scan(&data); e != nil {
				return e
			}
			var item RSSItem
			if e := json.Unmarshal(data, &item); e != nil {
				return e
			}
			if (item.StandardEnclosuresJSON != "") != repeated {
				t.Fatal("raw declaration state lost")
			}
			return nil
		}))
		now, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if now.hash != v.hash || now.name != v.name || now.folder != v.folder || now.protected {
			t.Fatal("original changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, now.folder, now.name), raw)
	}
	feed = body(one + tag(loc, "1", "audio/flac"))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, true)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	next, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if m.Generation != next.Generation {
		t.Fatal("quiet poll churn")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check(r, true)
	// A later distinct declaration leaves the first, archived edition in
	// place; an unusable first declaration leaves out the entry, and the
	// archived episode stays as it is.
	feed = body(one + tag(strings.Replace(loc, "edition=1", "edition=2", 1), "1", "audio/mpeg"))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, true)
	feed = body(`<enclosure/>` + one)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "observations WHERE reason='damaged-entry'", 1)
	if now, e := loadVerificationTarget(ctx, r.catalogue, id, j.id); e != nil || now.hash != v.hash || now.name != v.name {
		t.Fatal("original changed", e)
	}
	feed = body(one)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, false)
	job, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if job.id != j.id || job.ep.EnclosureURL != loc {
		t.Fatal("wrong repair authority")
	}
}
