package podcairn

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Exercise the real catalogue transaction, not only parser throughput. The
// archive has no downloads yet; each item has an independent identity and
// explicit artwork-role absence, including the locator-based subset.
func TestMixedScopedCatalogueScale(t *testing.T) {
	for _, n := range []int{1000, 10000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := t.Context()
			r, _, _ := syntheticArchive(t)
			const source = "https://publisher.example/show/feed.xml"
			fixture := func(corrected, ambiguous bool) string {
				var b strings.Builder
				b.WriteString(`<rss xml:base="../media/"><channel><title>Series</title>`)
				for i := 0; i < n; i++ {
					guid := fmt.Sprintf("recording-%05d", i)
					if i%4 == 0 {
						guid = "  "
					}
					fmt.Fprintf(&b, `<item><guid>%s</guid><title>Recording %05d</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>`, guid, i)
					length := "42"
					if i%4 == 1 || corrected && i == 0 {
						length = "invalid"
					}
					if ambiguous && i == n-1 {
						// An unusable first declaration is never replaced by a
						// later one, so this entry is left out.
						b.WriteString(`<enclosure/>`)
					}
					fmt.Fprintf(&b, `<enclosure url="%05d.mp3" length="%s" type="audio/mpeg"/>`, i, length)
					if i%4 == 2 {
						fmt.Fprintf(&b, `<enclosure url="./%05d.mp3" length="43"/>`, i)
					}
					b.WriteString(`</item>`)
				}
				b.WriteString(`</channel></rss>`)
				return b.String()
			}
			body := fixture(false, false)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != source {
					t.Fatal("unexpected acquisition during feed poll")
				}
				return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
			})
			start := time.Now()
			id, e := createCatalogueSubscription(ctx, r, client, source)
			catMust(t, e)
			t.Logf("initial transaction including parse: %s (%d items)", time.Since(start), n)
			var generation uint64
			var identities string
			check := func(wantGeneration uint64) {
				t.Helper()
				catalogueCount(t, r.catalogue, "episodes", n)
				catalogueCount(t, r.catalogue, "accepted_items", n)
				catalogueCount(t, r.catalogue, "artwork_roles", 2*n+3)
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					var present, blank, unknown, positive int
					var current string
					if e := q.QueryRowContext(ctx, `SELECT count(*),sum(identity_kind='guidless'),sum(advisory_length IS NULL),sum(advisory_length=42) FROM episodes WHERE podcast_id=? AND phase='pending' AND availability='present'`, id).Scan(&present, &blank, &unknown, &positive); e != nil {
						return e
					}
					if present != n || blank != n/4 || unknown != n/2 || positive != n/2 {
						t.Fatal("mixed feed lost identity or advisory authority", present, blank, unknown, positive)
					}
					if e := q.QueryRowContext(ctx, `SELECT group_concat(episode_id,',') FROM (SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY ordinal)`, id).Scan(&current); e != nil {
						return e
					}
					if identities != "" && current != identities {
						t.Fatal("accepted identities changed")
					}
					identities = current
					return q.QueryRowContext(ctx, `SELECT generation FROM podcasts WHERE podcast_id=?`, id).Scan(&generation)
				}))
				if generation != wantGeneration {
					t.Fatal("unexpected accepted generation", generation, wantGeneration)
				}
			}
			check(1)
			start = time.Now()
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			t.Logf("quiet poll: %s", time.Since(start))
			check(1)
			body = fixture(false, true)
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			catalogueCount(t, r.catalogue, "accepted_items", n-1)
			catalogueCount(t, r.catalogue, "episodes WHERE availability='present'", n)
			catalogueCount(t, r.catalogue, "observations WHERE reason='damaged-entry'", 1)
			body = fixture(true, false)
			start = time.Now()
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			t.Logf("changed snapshot transaction: %s", time.Since(start))
			check(3)
			catalogueCount(t, r.catalogue, "observations", 0)
			catMust(t, r.catalogue.fullIntegrity(ctx))
		})
	}
}
