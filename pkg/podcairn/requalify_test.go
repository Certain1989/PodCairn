package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestHeldRequalificationNative(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	// Simulate the legacy ambiguous reason after a failed pre-publication attempt.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='media-or-name-unqualified' WHERE episode_id=?`, j.id)
		return e
	}))
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &before))
	report, e := planRequalification(ctx, r, testPodcastID, j.id)
	catMust(t, e)
	if report.Status != "fresh-source-check-required" {
		t.Fatal(report)
	}
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("plan wrote state")
	}
	// An unclaimed name in the actual directory is enough to retain the hold.
	rogue := filepath.Join(media, j.folder, "unknown.mp3")
	catMust(t, os.WriteFile(rogue, []byte("unknown"), 0640))
	if _, e = planRequalification(ctx, r, testPodcastID, j.id); e == nil {
		t.Fatal("unknown file admitted")
	}
	catMust(t, os.Remove(rogue))
	// Reconstruct the exact accepted feed from its stored raw observation.
	var raw []byte
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=?`, testPodcastID).Scan(&raw)
	}))
	var item RSSItem
	catMust(t, json.Unmarshal(raw, &item))
	data := []byte(fmt.Sprintf(`<rss><channel><title>Example</title><item><guid>%s</guid><title>%s</title><pubDate>%s</pubDate><enclosure url="%s" length="%s" type="%s"/></item></channel></rss>`, item.GUID, item.Title, item.PubDate, item.Enclosure.URL, item.Enclosure.Length, item.Enclosure.Type))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
			t.Fatal("conditional requalification")
		}
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {"application/rss+xml"}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	catMust(t, requalifyEpisode(ctx, r, client, legacyJob{slug: testPodcastID, episode: j.id, generation: uint64(j.generation), sourceGeneration: uint64(j.source)}))
	requeued, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if requeued.id != j.id || requeued.ordinal != j.ordinal {
		t.Fatal("identity changed")
	}
	b, e := os.ReadFile("testdata/media/chapters-v3.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(b), requeued))
	if _, e = planRequalification(ctx, r, testPodcastID, j.id); e == nil {
		t.Fatal("archived episode eligible")
	}
}

// An ordinary refresh records a rotated locator for a held GUID rather than
// adopting it. Only explicit requalification with a fresh independent match
// may use the new locator; unavailable or contradictory snapshots stay held.
func TestHeldRequalificationRotatedSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		title      string
		preobserve bool
		allow      bool
	}{
		{"fresh-rotation", 200, "Episode 0", false, true},
		{"previously-observed-rotation", 200, "Episode 0", true, true},
		{"contradictory-rotation", 200, "Different episode", false, false},
		{"source-unavailable", 503, "Episode 0", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='media-or-name-unqualified' WHERE episode_id=?`, j.id)
				return e
			}))
			var item RSSItem
			var raw []byte
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=?`, testPodcastID).Scan(&raw)
			}))
			catMust(t, json.Unmarshal(raw, &item))
			original := item.Enclosure.URL
			item.Enclosure.URL = "https://example.invalid/media/rotated?token=SyntheticRotation123"
			item.Title = tc.title
			if tc.preobserve {
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(j.generation), feedWith(item)))
			}
			var generation, source int64
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT generation,source_generation FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&generation, &source)
			}))
			data := []byte(fmt.Sprintf(`<rss><channel><title>Example</title><item><guid>%s</guid><title>%s</title><pubDate>%s</pubDate><enclosure url="%s" length="%s" type="%s"/></item></channel></rss>`, item.GUID, item.Title, item.PubDate, item.Enclosure.URL, item.Enclosure.Length, item.Enclosure.Type))
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Request: req, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {"application/rss+xml"}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})
			e = requalifyEpisode(ctx, r, client, legacyJob{slug: testPodcastID, episode: j.id, generation: uint64(generation), sourceGeneration: uint64(source)})
			if (e == nil) != tc.allow {
				t.Fatalf("requalify: %v", e)
			}
			var phase, loc, first string
			var ordinal uint32
			var observations int
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				if e := c.QueryRowContext(ctx, `SELECT phase,current_locator,exact_locator,ordinal FROM episodes WHERE episode_id=?`, j.id).Scan(&phase, &loc, &first, &ordinal); e != nil {
					return e
				}
				return c.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE episode_id=?`, j.id).Scan(&observations)
			}))
			if first != original || ordinal != j.ordinal {
				t.Fatal("original identity changed")
			}
			if tc.allow {
				if phase != "pending" || loc != item.Enclosure.URL || observations < 1 {
					t.Fatal("rotation not safely retained")
				}
			} else if phase != "held" || loc != original {
				t.Fatal("ambiguous or unavailable source requeued")
			}
		})
	}
}
