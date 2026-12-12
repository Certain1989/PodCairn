package podcairn

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestScheduledFileCompanionRespectsPodcastLock(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	body := []byte("Ordinary synthetic transcript.")
	catMust(t, runCompanionBoundaryBody(t, r, body, nil))
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&asset)
	}))
	type observation struct {
		cursor, status string
		count          int
		checked        int64
	}
	read := func() observation {
		t.Helper()
		var v observation
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			if e := q.QueryRowContext(ctx, `SELECT verification_companion_cursor FROM archive WHERE singleton=1`).Scan(&v.cursor); e != nil {
				return e
			}
			return q.QueryRowContext(ctx, `SELECT count(*),coalesce(max(status),''),coalesce(max(checked_at),-1) FROM companion_file_observations WHERE asset_id=?`, asset).Scan(&v.count, &v.status, &v.checked)
		}))
		return v
	}
	before := read()
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := defaultVerificationPassBudget()
	func() {
		unlock, ok := tryLockPodcast(testPodcastID)
		if !ok {
			t.Fatal("could not hold podcast lock")
		}
		defer unlock()
		worked, complete, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
		if !worked || complete || n != 0 || !errors.Is(err, errWriterBusy) {
			t.Fatalf("busy verification: worked=%t complete=%t bytes=%d error=%v", worked, complete, n, err)
		}
		if after := read(); after != before {
			t.Fatalf("busy verification changed observation or cursor: before=%+v after=%+v", before, after)
		}
	}()
	worked, _, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now.Add(time.Second), budget)
	catMust(t, err)
	if !worked || n != int64(len(body)) {
		t.Fatalf("released verification: worked=%t bytes=%d", worked, n)
	}
	if after := read(); after.cursor != asset || after.count != 1 || after.status != "verified" {
		t.Fatalf("released verification did not record checked progress: %+v", after)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
