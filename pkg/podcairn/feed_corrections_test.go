package podcairn

import (
	"context"
	"database/sql"
	"testing"
)

// Ordinary corrections of an episode that was not downloaded yet never strand
// it, while a GUID that reappears for another recording still holds it.
func TestPublisherCorrectionsKeepEpisode(t *testing.T) {
	const date, moved, address = "Mon, 05 Jan 2026 00:00:00 GMT", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/one.mp3?signature=a"
	for name, tc := range map[string]struct {
		guid        string
		change      func(*RSSItem)
		phase       string
		wantAddress string
	}{
		"date": {"g", func(v *RSSItem) { v.PubDate = moved }, "pending", address},
		"title and signature": {"g", func(v *RSSItem) {
			v.Title, v.Enclosure.URL = "Corrected", "https://example.invalid/audio/one.mp3?signature=b"
		}, "pending", "https://example.invalid/audio/one.mp3?signature=b"},
		"title and new file": {"g", func(v *RSSItem) { v.Title, v.Enclosure.URL = "Corrected", "https://example.invalid/audio/two.mp3" }, "pending", "https://example.invalid/audio/two.mp3"},
		"file and length":    {"g", func(v *RSSItem) { v.Enclosure.URL, v.Enclosure.Length = "https://example.invalid/audio/two.mp3", "999" }, "pending", "https://example.invalid/audio/two.mp3"},
		"title and date":     {"g", func(v *RSSItem) { v.Title, v.PubDate = "Corrected", moved }, "pending", address},
		"all": {"g", func(v *RSSItem) {
			v.Title, v.PubDate, v.Enclosure.URL = "Other", moved, "https://example.invalid/audio/two.mp3"
		}, "held", address},
		"no guid, title":       {"", func(v *RSSItem) { v.Title = "Corrected" }, "pending", address},
		"no guid, title, date": {"", func(v *RSSItem) { v.Title, v.PubDate = "Other", moved }, "held", address},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r, _, _ := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem(tc.guid, "Original", date, address)
			merge := func(item RSSItem) {
				t.Helper()
				var generation int64
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT generation FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&generation)
				}))
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(generation), feedWith(item)))
			}
			merge(item)
			changed := item
			tc.change(&changed)
			merge(changed)
			merge(changed)
			var phase, first, current, title string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(context.WithoutCancel(ctx), `SELECT phase,first_title,current_locator,title FROM episodes`).Scan(&phase, &first, &current, &title)
			}))
			if phase != tc.phase || first != "Original" || current != tc.wantAddress || phase == "pending" && title != changed.Title {
				t.Fatalf("phase %q, first title %q, address %q, title %q", phase, first, current, title)
			}
			catalogueCount(t, r.catalogue, "episodes", 1)
		})
	}
}
