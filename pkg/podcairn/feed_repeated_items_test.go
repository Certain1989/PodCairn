package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepeatedItemAdvisoryConsensus(t *testing.T) {
	a := sampleItem("recording", "Recording", "Mon, 05 Jan 2026 10:00:00 GMT", "https://media.example/recording.mp3?edition=1")
	a.Enclosure.Length, a.Enclosure.Type = "42", "audio/mpeg"
	for _, tc := range []struct {
		name   string
		alter  func(*RSSItem)
		count  int
		length int64
		valid  bool
	}{
		{"numeric spelling", func(v *RSSItem) { v.Enclosure.Length = " 42 " }, 1, 42, true},
		{"malformed size", func(v *RSSItem) { v.Enclosure.Length = "broken" }, 1, 0, false},
		{"contradictory size and type", func(v *RSSItem) { v.Enclosure.Length, v.Enclosure.Type = "43", "audio/flac" }, 1, 0, false},
		{"signed locator", func(v *RSSItem) { v.Enclosure.URL += "&version=2" }, 2, 0, false},
		{"title", func(v *RSSItem) { v.Title = "Other" }, 2, 0, false},
		{"note", func(v *RSSItem) { v.Description = "Other notes" }, 2, 0, false},
		{"lexical scope", func(v *RSSItem) {
			v.PublisherMetadata = `[{"Name":{"Local":"enclosure"},"ReferenceBase":"https://media.example/"}]`
		}, 2, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := a
			tc.alter(&b)
			for _, order := range [][2]RSSItem{{a, b}, {b, a}} {
				f := feedWith(order[0], order[1])
				groups, keys, _, e := validatedFeedObservations(f)
				catMust(t, e)
				if len(keys) != 1 || len(groups[keys[0]]) != tc.count || f.Channel.Items[0] != order[0] || f.Channel.Items[1] != order[1] {
					t.Fatal("raw item lost or wrong consensus")
				}
				if tc.count == 1 {
					v := groups[keys[0]][0]
					length, valid, e := itemAdvisoryLength(v.item)
					catMust(t, e)
					var declarations []RSSEnclosure
					catMust(t, json.Unmarshal([]byte(v.item.StandardEnclosuresJSON), &declarations))
					if len(declarations) != 2 || declarations[0] != order[0].Enclosure || declarations[1] != order[1].Enclosure || length != tc.length || valid != tc.valid || v.ep.EnclosureURL != a.Enclosure.URL {
						t.Fatal("advisory authority or raw declarations changed")
					}
				}
			}
		})
	}
	var variants []RSSItem
	for i := 0; i < 9; i++ {
		b := a
		b.Enclosure.Length = fmt.Sprint(i)
		variants = append(variants, b)
	}
	if _, _, _, e := validatedFeedObservations(feedWith(variants...)); !errors.Is(e, errXMLBounds) {
		t.Fatal("raw item variant cap bypass", e)
	}
}

func TestRepeatedItemAdvisoryLifecycle(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const source = "https://publisher.example/series.xml"
	item := func(guid, length, typ string) string {
		return fmt.Sprintf(`<item><guid>%s</guid><title>Recording %s</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/%s.mp3" length="%s" type="%s"/></item>`, guid, guid, guid, length, typ)
	}
	wrap := func(items ...string) string {
		return `<rss><channel><title>Series</title>` + strings.Join(items, "") + `</channel></rss>`
	}
	first, second := item("first", fmt.Sprint(len(raw)), "audio/mpeg"), item("second", fmt.Sprint(len(raw)), "audio/mpeg")
	badFirst, badSecond := item("first", "malformed", "audio/flac"), item("second", "malformed", "audio/flac")
	body := wrap(first, second)
	etag := `"initial"`
	notModified := false
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		if req.URL.String() != source {
			t.Fatal("wrong source")
		}
		if notModified {
			if req.Header.Get("If-None-Match") != etag {
				t.Fatal("wrong conditional scope")
			}
			return &http.Response{StatusCode: 304, Request: req, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		resp := syntheticResponse(req, []byte(body), "application/rss+xml")
		resp.Header.Set("ETag", etag)
		return resp, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	pending, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	// An actual durable acquisition intent must prevent changing the accepted
	// scope, even when the new declarations are safely reconcilable.
	_, e = beginAcquisition(ctx, r.catalogue, pending.id, pending.source, pending.generation)
	catMust(t, e)
	body, etag = wrap(first, badFirst, second, badSecond), `"duplicate"`
	if e = refreshCatalogue(ctx, r, client, id, nil); e == nil {
		t.Fatal("in-flight scope overwritten")
	}
	catalogueCount(t, r.catalogue, "accepted_items", 2)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	// A never-created stage can be recovered without losing the episode.
	catMust(t, recoverAcquisitions(ctx, r))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "episodes", 2)
	catalogueCount(t, r.catalogue, "accepted_items", 4)
	check := func() {
		t.Helper()
		next, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if next.hash != before.hash || next.folder != before.folder || next.name != before.name {
			t.Fatal("original identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, next.folder, next.name), raw)
		repair, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if repair.id != j.id || repair.ep.EnclosureLength != int64(len(raw)) {
			t.Fatal("repair lost scoped witness")
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var n int
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND advisory_length=?`, id, len(raw)).Scan(&n); e != nil {
				return e
			}
			if n != 2 {
				t.Fatal("prior positive witnesses erased")
			}
			return nil
		}))
	}
	check()
	notModified = true
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	notModified = false
	check()
	body, etag = wrap(badSecond, second, badFirst, first), `"reverse"`
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE episode_id=?`, pending.id)
		return e
	}))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	next, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if next.id != pending.id || next.ep.EnclosureLength != int64(len(raw)) {
		t.Fatal("requalification lost identity or witness")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, next))
	body, etag = wrap(first, second), `"corrected"`
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check()
	if _, e = nextCatalogueJob(ctx, r.catalogue, id); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("duplicate acquisition survived", e)
	}
}

// A source generation is part of the authority for a locator-only episode.
// A new feed's matching relative spelling and even the same resolved URL
// cannot reinterpret a previously allocated identity across source rotation.
func TestScopedBlankGUIDSourceRotation(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const first = "https://publisher.example/show/feed.xml"
	const second = "https://publisher.example/other/feed.xml"
	const loc = "https://media.example/recording%2Fpart.mp3?edition=sample"
	body := `<rss xml:base="https://media.example/"><channel><title>Series</title><item><guid>  </guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="recording%2Fpart.mp3?edition=sample"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case first, second:
			return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
		case loc:
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("wrong scoped resource")
			return nil, nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, first)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if j.ep.EnclosureURL != loc {
		t.Fatal("wrong original locator")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var kind string
		if e := q.QueryRowContext(ctx, `SELECT identity_kind FROM episodes WHERE podcast_id=? AND episode_id=?`, id, j.id).Scan(&kind); e != nil {
			return e
		}
		if kind != "guidless" {
			t.Fatal("wrong original locator identity")
		}
		return nil
	}))
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.FeedURL = second; return true }))
	if _, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, j.id); !errors.Is(e, errRepairHeld) {
		t.Fatal("obsolete accepted source authorized repair", e)
	}
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check := func(rr *archiveRoots) {
		t.Helper()
		catalogueCount(t, rr.catalogue, "episodes", 1)
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			var original, current, phase, kind, reason string
			var source int64
			if e := q.QueryRowContext(ctx, `SELECT exact_locator,current_locator,phase,identity_kind,locator_source_generation,coalesce(error_code,'') FROM episodes WHERE podcast_id=? AND episode_id=?`, id, j.id).Scan(&original, &current, &phase, &kind, &source, &reason); e != nil {
				return e
			}
			if original != loc || current != loc || phase != "archived" || kind != "guidless" || source != j.source || reason != "identity-uncertain" {
				t.Fatal("new source reinterpreted historical locator identity")
			}
			return nil
		}))
		if _, _, e := loadUpstreamRepairJob(ctx, rr.catalogue, id, j.id); !errors.Is(e, errRepairHeld) {
			t.Fatal("uncorroborated source authorized repair", e)
		}
		if _, e := nextCatalogueJob(ctx, rr.catalogue, id); !errors.Is(e, sql.ErrNoRows) {
			t.Fatal("new acquisition survived", e)
		}
		after, e := loadVerificationTarget(ctx, rr.catalogue, id, j.id)
		catMust(t, e)
		if after.hash != before.hash || after.folder != before.folder || after.name != before.name {
			t.Fatal("original archive identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, after.folder, after.name), raw)
	}
	check(r)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r)
}

func TestRepeatedItemExtensionEvidence(t *testing.T) {
	const prefix = `<rss xmlns:x="urn:synthetic"><channel><title>Series</title>`
	item := func(length, extension string) string {
		return `<item><guid>recording</guid><title>Recording</title><enclosure url="https://media.example/audio.mp3" length="` + length + `"` + extension + `</enclosure></item>`
	}
	for _, tc := range []struct{ first, second string }{
		{` x:edition="one">`, ` x:edition="two">`},
		{`><x:edition>one</x:edition>`, `><x:edition>two</x:edition>`},
	} {
		f, e := ParseFeed([]byte(prefix + item("42", tc.first) + item("43", tc.second) + `</channel></rss>`))
		catMust(t, e)
		if !strings.Contains(f.Channel.Items[0].PublisherMetadata, "one") || !strings.Contains(f.Channel.Items[1].PublisherMetadata, "two") {
			t.Fatal("non-advisory enclosure extension lost")
		}
		groups, keys, _, e := validatedFeedObservations(f)
		catMust(t, e)
		if len(keys) != 1 || len(groups[keys[0]]) != 2 {
			t.Fatal("contradictory extension evidence coalesced")
		}
	}
}
