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

func TestAdvisoryEnclosureLength(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		length int64
		valid  bool
	}{
		{"", 0, true}, {"0", 0, true}, {"1", 1, true}, {" \t42\r\n", 42, true},
		{"9223372036854775807", 9223372036854775807, true},
		{" ", 0, false}, {"broken", 0, false}, {"-1", 0, false},
		{"9223372036854775808", 0, false}, {"42 bytes", 0, false}, {"1.5", 0, false},
	} {
		n, valid := advisoryEnclosureLength(tc.raw)
		if n != tc.length || valid != tc.valid {
			t.Fatalf("length %q: %d %v", tc.raw, n, valid)
		}
		item := RSSItem{GUID: "recording", Enclosure: RSSEnclosure{URL: "https://media.example/recording.mp3", Length: tc.raw}}
		ep, e := observe(item)
		catMust(t, e)
		if ep.EnclosureLength != tc.length || item.Enclosure.Length != tc.raw {
			t.Fatal("raw declaration or normalized witness changed")
		}
	}
}

func TestMalformedAdvisoryLengthDoesNotStarveFeed(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const date = "Mon, 05 Jan 2026 10:00:00 GMT"
	item := func(guid, length string) string {
		return fmt.Sprintf(`<item><guid>%s</guid><title>Recording %s</title><pubDate>%s</pubDate><enclosure url="https://media.example/%s.mp3" length="%s"/></item>`, guid, guid, date, guid, length)
	}
	wrap := func(items string) string { return `<rss><channel><title>Series</title>` + items + `</channel></rss>` }
	body := wrap(item("first", strconv.Itoa(len(raw))))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	var additional strings.Builder
	for i := 0; i < 1000; i++ {
		additional.WriteString(item(fmt.Sprintf("extra-%04d", i), "1"))
	}
	body = wrap(item("first", "not-a-size") + additional.String())
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "episodes", 1001)
	catalogueCount(t, r.catalogue, "accepted_items", 1001)
	check := func(r *archiveRoots, wantRaw string) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var length, source int64
			if e := q.QueryRowContext(ctx, `SELECT advisory_length,locator_source_generation FROM episodes WHERE episode_id=?`, j.id).Scan(&length, &source); e != nil {
				return e
			}
			if length != int64(len(raw)) || source != j.source {
				t.Fatal("positive witness or source lost")
			}
			var data []byte
			if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=0`, id).Scan(&data); e != nil {
				return e
			}
			var item RSSItem
			if e := json.Unmarshal(data, &item); e != nil {
				return e
			}
			if item.GUID != "first" || item.Enclosure.Length != wantRaw {
				t.Fatal("raw advisory or identity lost")
			}
			return nil
		}))
		v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if v.hash != before.hash || v.name != before.name || v.folder != before.folder || v.protected {
			t.Fatal("original identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, v.folder, v.name), raw)
	}
	check(r, "not-a-size")
	repair, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if repair.ep.EnclosureLength != int64(len(raw)) {
		t.Fatal("repair lost retained advisory witness")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check(r, "not-a-size")
	body = wrap(item("first", strconv.Itoa(len(raw))) + additional.String())
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, strconv.Itoa(len(raw)))
	catalogueCount(t, r.catalogue, "episodes", 1001)
}

func TestMalformedAdvisoryUnknownTransport(t *testing.T) {
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, tc := range []struct {
		name      string
		prior     bool
		truncated bool
	}{
		{name: "unknown-complete"},
		{name: "known-witness-mismatch", prior: true},
		{name: "truncated-framing", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			body := func(length string) string {
				return `<rss><channel><title>Series</title><item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/recording.mp3" length="` + length + `"/></item></channel></rss>`
			}
			feed := body("-1")
			if tc.prior {
				feed = body(strconv.Itoa(len(raw) + 1))
			}
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "media.example" {
					return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
				}
				if tc.truncated {
					resp := syntheticResponse(req, raw[:len(raw)/2], "audio/mpeg")
					resp.ContentLength = int64(len(raw))
					return resp, nil
				}
				resp := syntheticResponse(req, raw, "audio/mpeg")
				resp.ContentLength = -1
				resp.ProtoMajor = 2 // states its end without a length
				return resp, nil
			})
			id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
			catMust(t, e)
			if tc.prior {
				feed = body("-1")
				catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			}
			job, e := nextCatalogueJob(ctx, r.catalogue, id)
			catMust(t, e)
			e = ingestCatalogueEpisode(ctx, r, client, job)
			if tc.prior || tc.truncated {
				if !errors.Is(e, errMediaLength) {
					t.Fatalf("incomplete transfer not refused: %v", e)
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				return
			}
			catMust(t, e)
			v, e := loadVerificationTarget(ctx, r.catalogue, id, job.id)
			catMust(t, e)
			assertUpgradeBytes(t, filepath.Join(media, v.folder, v.name), raw)
		})
	}
}
