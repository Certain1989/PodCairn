package podcairn

import (
	"database/sql"
	"errors"
	"os"
	"strings"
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

// Exercise the real repair and deletion fault boundaries while their existing
// podcast lock is held, not just a synthetic held mutex.
func TestScheduledCompanionDuringRepairAndDeletion(t *testing.T) {
	ctx := t.Context()
	body := []byte("Ordinary synthetic transcript.")
	cfg, backup, asset, _ := companionRepairFixtureBody(t, body)
	cfg.RepairBackupDir = backup
	path := companionRepairPath(cfg, asset)
	catMust(t, os.Remove(path))
	r, err := acquireConfiguredRoots(ctx, cfg, false, false, false)
	catMust(t, err)
	defer r.Close()
	req := localRequest{Action: "companion-repair-preview", Companion: asset, RepairMode: "missing-exact"}
	preview, err := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
	catMust(t, err)
	req.Action, req.Transaction, req.Token, req.Confirm = "companion-repair-confirm", preview.Transaction, preview.Token, true
	now := time.Now().UTC().Truncate(time.Millisecond)
	checkBusy := func(newSweep bool) {
		t.Helper()
		read := func() string {
			var state string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT verification_companion_cursor||':'||coalesce((SELECT status||':'||checked_at FROM companion_file_observations WHERE asset_id=?),'none') FROM archive WHERE singleton=1`, asset).Scan(&state)
			}))
			return state
		}
		before := read()
		if newSweep {
			// Starting a new sweep resets the old cursor, independently of observation.
			before = before[strings.IndexByte(before, ':'):]
		}
		worked, complete, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
		if !worked || complete || n != 0 || !errors.Is(err, errWriterBusy) || read() != before {
			t.Fatalf("concurrent verification: worked=%t complete=%t bytes=%d error=%v", worked, complete, n, err)
		}
	}
	checked := false
	_, err = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, func(step string) error {
		if step == "companion-repair-approved" {
			checkBusy(false)
			checked = true
		}
		return nil
	})
	catMust(t, err)
	if !checked {
		t.Fatal("repair boundary not exercised")
	}
	repairBytes(t, path, body)
	worked, _, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now.Add(time.Second), defaultVerificationPassBudget())
	catMust(t, err)
	if !worked || n != int64(len(body)) {
		t.Fatal("no verification progress after repair", worked, n)
	}
	// Let the first sweep finish before beginning the next interval.
	catMust(t, runScheduledVerification(ctx, r, time.Hour, now.Add(2*time.Second), verificationPassBytes, nil))
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	meta, err := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, err)
	catMust(t, beginConfirmedDeletion(ctx, r, testPodcastID, meta.Generation, 0, false, 1))
	now = now.Add(2 * time.Hour)
	checked = false
	done, err := processDeletion(ctx, r, testPodcastID, func(step string) error {
		if step == "deletion-unlinking" && !checked {
			checkBusy(true)
			checked = true
		}
		return nil
	})
	catMust(t, err)
	if !checked || !done {
		t.Fatal("deletion boundary not exercised or deletion incomplete", checked, done)
	}
	catalogueCount(t, r.catalogue, "companion_files", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
