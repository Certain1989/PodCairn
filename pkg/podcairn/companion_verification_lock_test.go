package podcairn

import (
	"database/sql"
	"os"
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
	incomplete := func() (failed bool) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_failed FROM archive`).Scan(&failed)
		}))
		return failed
	}
	catchUp := func() {
		t.Helper()
		for at := (catchUpCursor{class: verificationClassCount}); !at.done; {
			var e error
			at, e = verifyCatchUp(ctx, r, at)
			catMust(t, e)
		}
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
		if !worked || complete || n != 0 || err != nil {
			t.Fatalf("busy verification: worked=%t complete=%t bytes=%d error=%v", worked, complete, n, err)
		}
		before.cursor = asset // other files have their turn
		if after := read(); after != before {
			t.Fatalf("busy verification changed observation: before=%+v after=%+v", before, after)
		}
		if incomplete() || len(r.leftOut.later) != 1 {
			t.Fatal("not only noted for later")
		}
		catchUp()
		if after := read(); after != before || incomplete() || len(r.leftOut.later) != 1 {
			t.Fatal("ended although the podcast is still in use")
		}
	}()
	catchUp()
	if incomplete() || len(r.leftOut.later) != 0 {
		t.Fatal("still noted")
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
	checkBusy := func() {
		t.Helper()
		read := func() string {
			var state string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT coalesce((SELECT status||':'||checked_at FROM companion_file_observations WHERE asset_id=?),'none')`, asset).Scan(&state)
			}))
			return state
		}
		before := read()
		worked, complete, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
		if !worked || complete || n != 0 || err != nil || read() != before || len(r.leftOut.later) != 1 {
			t.Fatalf("concurrent verification: worked=%t complete=%t bytes=%d error=%v", worked, complete, n, err)
		}
	}
	checked := false
	_, err = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, func(step string) error {
		if step == "companion-repair-approved" {
			checkBusy()
			checked = true
		}
		return nil
	})
	catMust(t, err)
	if !checked {
		t.Fatal("repair boundary not exercised")
	}
	repairBytes(t, path, body)
	if _, err = verifyCatchUp(ctx, r, catchUpCursor{class: verificationClassCount}); err != nil || len(r.leftOut.later) != 0 {
		t.Fatal("no verification progress after repair", err)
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
			checkBusy()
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

// Nothing can be found out about the extras of a podcast that is held, so
// nothing is recorded about them, whoever verifies.
func TestExtrasOfHeldPodcastWait(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	catMust(t, runCompanionBoundaryBody(t, r, []byte("Ordinary synthetic transcript."), nil))
	write := func(statement string) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, statement); return e }))
	}
	write(`DELETE FROM companion_file_observations`)
	write(`UPDATE podcasts SET held_reason='folder-unavailable'`)
	catMust(t, runScheduledVerification(ctx, r, time.Hour, time.Now(), verificationPassBytes, nil))
	for at := (catchUpCursor{}); !at.done; {
		var e error
		at, e = verifyCatchUp(ctx, r, at)
		catMust(t, e)
	}
	report, e := verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.CompanionOutcomes["held"] != 1 || report.CompanionsDamaged != 0 || report.Status != "degraded" {
		t.Fatalf("%+v", report)
	}
	catalogueCount(t, r.catalogue, "companion_file_observations", 0)
	write(`UPDATE podcasts SET held_reason=NULL`)
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.CompanionOutcomes["verified"] != 1 {
		t.Fatalf("%+v", report)
	}
}

// What a pass leaves for later because the podcast is in use counts against its
// limits, and the round doesn't stop at each of these files.
func TestFilesInUseCountInThePass(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	body := []byte("Ordinary synthetic transcript.")
	catMust(t, runCompanionBoundaryBody(t, r, body, nil))
	used := func() (n int64, failed bool) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_bytes,verification_failed FROM archive`).Scan(&n, &failed)
		}))
		return
	}
	unlock, _ := tryLockPodcast(testPodcastID)
	now := time.Now()
	for range 4 {
		_, _, _, e := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
		catMust(t, e)
	}
	if n, failed := used(); n != int64(len(body)) || failed || len(r.leftOut.later) != 1 {
		t.Fatal(n, failed, r.leftOut.later)
	}
	for at, turns := (catchUpCursor{}), 0; !at.done; turns++ {
		var e error
		if at, e = verifyCatchUp(ctx, r, at); e != nil || turns > 0 {
			t.Fatal("stopped at a file in use", e)
		}
	}
	// Meanwhile the podcast is held: that is not incomplete either.
	unlock()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET held_reason='folder-unavailable'`)
		return e
	}))
	_, e := verifyCatchUp(ctx, r, catchUpCursor{class: verificationClassCount})
	catMust(t, e)
	if _, failed := used(); failed || len(r.leftOut.later) != 0 {
		t.Fatal("a held file is reported", failed)
	}
}

// A file that was passed over and is larger than what the pass paid for waits
// for the next one.
func TestGrownFileWaitsForTheNextPass(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	catMust(t, runCompanionBoundaryBody(t, r, []byte("Ordinary synthetic transcript."), nil))
	forget := func() {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `DELETE FROM companion_file_observations`)
			return e
		}))
	}
	forget()
	var key verificationKey
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&key.id)
	}))
	key.class = verificationClassCompanion
	round := func(waiting, checked int) {
		t.Helper()
		// The look for files that were never checked leaves it alone too.
		for at := (catchUpCursor{}); !at.done; {
			var e error
			at, e = verifyCatchUp(ctx, r, at)
			catMust(t, e)
		}
		catalogueCount(t, r.catalogue, "companion_file_observations", checked)
		if len(r.leftOut.later) != waiting || len(r.leftOut.files) != 0 {
			t.Fatal("waiting", r.leftOut.later, r.leftOut.files)
		}
	}
	r.leftOut.inUse(key, laterFile{podcast: testPodcastID, size: 10})
	round(1, 0)
	round(1, 0)
	r.leftOut.inUse(key, laterFile{podcast: testPodcastID, size: 30})
	round(0, 1)
	// One that gave no result has a pause and keeps its turn.
	forget()
	r.leftOut.inUse(key, laterFile{podcast: testPodcastID, size: 30})
	r.rechecks.add(key, time.Now())
	round(1, 0)
	r.rechecks.end(key)
	round(0, 1)
	// The next pass checks a larger one, or another reason ends its wait.
	forget()
	r.leftOut.inUse(key, laterFile{podcast: testPodcastID, size: 10})
	round(1, 0)
	catMust(t, runScheduledVerification(ctx, r, time.Hour, time.Now().Add(100*24*time.Hour), verificationPassBytes, nil))
	round(0, 1)
	forget()
	r.leftOut.inUse(key, laterFile{podcast: testPodcastID, size: 10})
	r.leftOut.tooLarge(key)
	r.leftOut.begin(false, true)
	r.leftOut.begin(false, true)
	round(0, 1)
}
