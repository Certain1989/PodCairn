package podcairn

import (
	"database/sql"
	"net/http"
	"testing"
	"time"
)

// Work in progress is not damage: while a request is open, or episodes and
// companions still wait for their first attempt, the pages keep the title and
// do not report a degraded or held archive.
func TestArchiveInProgressIsNotDegraded(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	const source = "https://feeds.example/show.xml"
	feed := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Progress Show</title><item><guid>one</guid><title>Part one</title><podcast:transcript url="https://media.example/one.vtt" type="text/vtt"/><enclosure url="https://media.example/one.mp3" type="audio/mpeg"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	ctx := t.Context()
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	check := func(health string, held bool) archiveStatus {
		t.Helper()
		s, e := summarizeCatalogue(ctx, r.catalogue, id, true)
		catMust(t, e)
		listed, e := summarizeCatalogue(ctx, r.catalogue, id, false)
		catMust(t, e)
		if s.presented.Title != "Progress Show" || listed.presented.Title != "Progress Show" {
			t.Fatalf("title hidden: %q / %q", s.presented.Title, listed.presented.Title)
		}
		if s.integrity.Health != health || listed.integrity.Health != health || (s.integrity.Held+s.integrity.IntentHeld > 0) != held {
			t.Fatalf("status %+v, want %q", s.integrity, health)
		}
		return s.integrity
	}
	if a := check("In progress", false); a.Pending != 1 || a.CompanionPending != 1 || a.CompanionIncomplete != 0 {
		t.Fatalf("pending work: %+v", a)
	}
	hold := func(reason any) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=? WHERE podcast_id=?`, reason, id)
			return e
		}))
	}
	hold("ancillary-fetch")
	check("In progress", false)
	hold("folder-unavailable")
	check("Degraded", true)
	hold(nil)
	// The delivery and acquisition view keeps withholding labels meanwhile.
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	txn, e := beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	catMust(t, e)
	catMust(t, beginMediaProtection(ctx, r.catalogue, &j, txn, nil))
	check("In progress", false)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return classifyCatalogue(ctx, q, id, &m) }))
	if podcastLabel(&m) != "Podcast" {
		t.Fatal("open request qualified labels for delivery")
	}
	// A companion that failed is an actual problem.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET failures=1,failure_state='retry',failed_at=? WHERE podcast_id=?`, time.Now().UnixMilli(), id)
		return e
	}))
	if a := check("Degraded", false); a.CompanionIncomplete != 1 || a.CompanionPending != 0 {
		t.Fatalf("failed companion: %+v", a)
	}
}
