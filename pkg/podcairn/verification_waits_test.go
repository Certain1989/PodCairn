package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// copying is a context in which something else keeps putting files into a folder.
type copying struct {
	context.Context
	dir string
	n   *atomic.Int64
}

func (c copying) Err() error {
	_ = os.WriteFile(filepath.Join(c.dir, fmt.Sprintf("copied-%d.txt", c.n.Add(1))), nil, 0o640)
	return c.Context.Err()
}

type archivedState struct {
	t  *testing.T
	r  *archiveRoots
	id string
}

func (v archivedState) hold() (hold string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT coalesce(held_reason,'') FROM podcasts WHERE podcast_id=?`, v.id).Scan(&hold)
	}))
	return hold
}

func (v archivedState) statuses() (all string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT (SELECT group_concat(verification_status,' ') FROM (SELECT verification_status FROM episodes WHERE podcast_id=?1 AND phase='archived' ORDER BY ordinal))||' '||(SELECT verification_status FROM artwork_evidence WHERE podcast_id=?1)`, v.id).Scan(&all)
	}))
	return all
}

func (v archivedState) write(query string, args ...any) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.write(v.t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
}

func (v archivedState) catchUp() {
	v.t.Helper()
	at := catchUpCursor{}
	for steps := 0; !at.done; steps++ {
		var e error
		if at, e = verifyCatchUp(v.t.Context(), v.r, at); e != nil || steps > 50 {
			v.t.Fatal("catch-up", steps, e)
		}
	}
}

func TestBusyFolderHoldsNothing(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	path := filepath.Join(media, folder)
	catMust(t, verifyAll(ctx, r, id))
	want := "verified verified verified"
	if v.statuses() != want {
		t.Fatal(v.statuses())
	}
	busy := copying{ctx, path, new(atomic.Int64)}
	if e = inventoryPodcastClaims(busy, r, id); !unseen(e) || !passingInventory(e) || busy.n.Load() == 0 {
		t.Fatal("unfinished listing", e, busy.n.Load())
	}
	if v.hold() != "" {
		t.Fatal("an unfinished listing holds the podcast:", v.hold())
	}
	recording := v.recording()
	if status, _, e := verifyCatalogueEpisode(busy, r, id, recording, maxEpisodeBytes); status != "verified" && !unseen(e) {
		t.Fatal("while files are copied into the folder:", status, e)
	}
	if v.statuses() != want {
		t.Fatal("an unfinished look has a result:", v.statuses())
	}
	catMust(t, inventoryPodcastClaims(ctx, r, id))

	st, e := os.Stat(path)
	catMust(t, e)
	catMust(t, os.Chmod(path, 0))
	defer os.Chmod(path, st.Mode())
	if e = inventoryPodcastClaims(ctx, r, id); !passingInventory(e) || v.hold() != "" {
		t.Fatal("folder that nobody can open", e, v.hold())
	}
	// A folder with other permissions holds the podcast, and nothing is said
	// about the files in it.
	catMust(t, os.Chmod(path, 0o777))
	catMust(t, inventoryPodcastClaims(ctx, r, id))
	if v.hold() != "folder-unavailable" {
		t.Fatal(v.hold())
	}
	if status, _, e := verifyCatalogueEpisode(ctx, r, id, recording, maxEpisodeBytes); status != "held" || e != nil {
		t.Fatal(status, e)
	}
	report, e := verifyPodcast(ctx, r, id, "")
	if e != nil || report.AudioOutcomes["held"] != 2 || report.CoverStatus != "held" || report.Status != "degraded" {
		t.Fatal(report, e)
	}
	v.catchUp()
	if v.statuses() != want {
		t.Fatal("a hold is taken for a result:", v.statuses())
	}
	catMust(t, os.Chmod(path, st.Mode()))
	catMust(t, inventoryPodcastClaims(ctx, r, id))
	if v.hold() != "" {
		t.Fatal(v.hold())
	}

	// Unclear results are looked at again soon.
	for _, status := range []string{"ambiguous", "unstable"} {
		old := time.Now().Add(-2 * time.Hour).UnixMilli()
		v.write(`UPDATE episodes SET verification_status=?,checked_at=?`, status, old)
		v.write(`UPDATE artwork_evidence SET verification_status=?,checked_at=?`, status, old)
		v.catchUp()
		if v.statuses() != want {
			t.Fatal(status, "stays:", v.statuses())
		}
	}
}

func (v archivedState) recording() (id string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT episode_id FROM episodes WHERE podcast_id=? AND phase='archived' ORDER BY episode_id LIMIT 1`, v.id).Scan(&id)
	}))
	return id
}

func verifyAll(ctx context.Context, r *archiveRoots, id string) error {
	_, e := verifyPodcast(ctx, r, id, "")
	return e
}

// One file that cannot be verified does not keep the others from it.
func TestFailingFileLeavesOthers(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	recording := v.recording()
	v.write(`CREATE TRIGGER failing BEFORE UPDATE OF checked_at ON episodes WHEN new.episode_id='` + recording + `' AND new.checked_at IS NOT NULL BEGIN SELECT RAISE(ABORT,'failing'); END`)
	checked := func() (failing, others, cover, failed int) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT (SELECT count(checked_at) FROM episodes WHERE episode_id=?1),(SELECT count(checked_at) FROM episodes WHERE episode_id!=?1),(SELECT count(checked_at) FROM artwork_evidence),verification_failed FROM archive`, recording).Scan(&failing, &others, &cover, &failed)
		}))
		return
	}
	reset := func() {
		v.write(`UPDATE episodes SET checked_at=NULL`)
		v.write(`UPDATE artwork_evidence SET checked_at=NULL`)
	}
	reset()
	report, e := verifyPodcast(ctx, r, id, "")
	if e == nil || report.Status != "incomplete" {
		t.Fatal(report, e)
	}
	if failing, others, cover, _ := checked(); failing != 0 || others != 1 || cover != 1 {
		t.Fatal("manual verification:", failing, others, cover)
	}

	// The same within one regular pass, which stays marked as incomplete.
	reset()
	now := time.Now().UTC()
	if e = runScheduledVerification(ctx, r, time.Hour, now, verificationPassBytes, nil); e != nil && !strings.Contains(e.Error(), "failing") {
		t.Fatal(e)
	}
	for range 20 {
		_, done, _, e := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
		if done {
			break
		}
		if e != nil && !strings.Contains(e.Error(), "failing") {
			t.Fatal(e)
		}
	}
	if failing, others, cover, failed := checked(); failing != 0 || others != 1 || cover != 1 || failed != 1 {
		t.Fatal("regular pass:", failing, others, cover, failed)
	}
	v.write(`DROP TRIGGER failing`)
	v.write(`UPDATE archive SET verification_started=NULL`)
	for range 20 {
		_, done, _, e := scheduledVerificationTurn(ctx, r, time.Hour, now.Add(2*time.Hour), defaultVerificationPassBudget())
		catMust(t, e)
		if done {
			break
		}
	}
	if _, _, _, failed := checked(); failed != 0 {
		t.Fatal("a complete pass stays marked")
	}
}

// A pass that left out a file because nobody could look at it is incomplete.
func TestLeftOutFileMakesPassIncomplete(t *testing.T) {
	ctx := t.Context()
	r, _, _, _, _ := deletionFixture(t)
	now := time.Now().UTC()
	left := true
	for pass, want := range []int{1, 0} {
		for range 20 {
			var probe func(context.Context) error
			if left {
				left, probe = false, func(context.Context) error { return errInspectionUncertain }
			}
			_, done, _, e := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, defaultVerificationPassBudget(), probe)
			if e != nil && !errors.Is(e, errInspectionUncertain) {
				t.Fatal(e)
			}
			if done {
				break
			}
		}
		var failed int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_failed FROM archive`).Scan(&failed)
		}))
		if failed != want {
			t.Fatal("pass", pass, "failed", failed)
		}
		now = now.Add(2 * time.Hour)
	}
}

// A file that takes too long ends the pass, but the next one goes on after it.
func TestSlowFileLeavesOthers(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	cursors := map[string]bool{}
	now := time.Now().UTC()
	tried := 0
	for range 6 {
		for range 10 {
			_, done, _, e := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, defaultVerificationPassBudget(), func(context.Context) error {
				tried++
				return context.DeadlineExceeded
			})
			if e != nil && !errors.Is(e, context.DeadlineExceeded) {
				t.Fatal(e)
			}
			if done {
				break
			}
		}
		var cursor string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_cursor FROM archive`).Scan(&cursor)
		}))
		cursors[cursor] = true
		now = now.Add(2 * time.Hour)
	}
	if !cursors[v.recording()] || tried > 7 {
		t.Fatal("no progress", cursors, tried)
	}
}

// The same for a file that is too slow only because others came before it.
func TestSlowFileAfterOthersIsPassed(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	now := time.Now().UTC()
	v.write(`UPDATE archive SET verification_class=1,verification_started=1,verification_pass_complete=1`)
	tried := 0
	for range 6 {
		// New pictures and extras are due in every pass.
		v.write(`UPDATE archive SET verification_cover_podcast_cursor='',verification_cover_claim_cursor='',verification_companion_cursor='',verification_wrapped=verification_wrapped&1`)
		for range 10 {
			var class int
			var cursor string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT verification_class,verification_cursor FROM archive`).Scan(&class, &cursor)
			}))
			if tried > 0 && cursor != "" {
				return
			}
			var probe func(context.Context) error
			if class == verificationClassAudio {
				tried++
				probe = func(context.Context) error { return context.DeadlineExceeded }
			}
			worked, done, _, _ := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, defaultVerificationPassBudget(), probe)
			if done || !worked {
				break
			}
		}
		now = now.Add(2 * time.Hour)
	}
	t.Fatal("never passed over", tried)
}

// Without its private folder a feed leaves out only the recordings from it.
func TestPrivateFolderHoldsOnlyItsRecordings(t *testing.T) {
	for _, how := range []string{"missing", "unsafe"} {
		t.Run(how, func(t *testing.T) {
			v := newCheckedArchive(t)
			var copies int
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT count(*) FROM delivery_copies c JOIN episodes e USING(episode_id) WHERE e.podcast_id=?`, v.id).Scan(&copies)
			}))
			before := strings.Count(v.list(), "<item>")
			if copies == 0 || before <= copies {
				t.Fatal("fixture", before, copies)
			}
			path := filepath.Join(v.media, archivePrivate, protectedFolder(v.id))
			if how == "missing" {
				catMust(t, os.Rename(path, path+"-away"))
			} else {
				catMust(t, os.Chmod(path, 0o777))
			}
			if n := strings.Count(v.listed(), "<item>"); n != before-copies {
				t.Fatal("listed", n, "of", before, "with", copies, "copies")
			}
			if how == "missing" {
				catMust(t, os.Rename(path+"-away", path))
			} else {
				catMust(t, os.Chmod(path, 0o700))
			}
			if n := strings.Count(v.listed(), "<item>"); n < before-copies {
				t.Fatal("afterwards", n)
			}
		})
	}
}

// listed is the feed as soon as it is served.
func (v *checkedArchive) listed() string {
	v.t.Helper()
	for range 40 {
		if s := v.list(); s != "later" {
			return s
		}
		time.Sleep(100 * time.Millisecond)
	}
	v.t.Fatal("never served")
	return ""
}

// While passes check one file each, the mark stays until the file that was left
// out has its turn again. A file that nobody looked at ends no mark either.
func TestLeftOutFileKeepsItsMark(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	now := time.Now().UTC()
	budget := defaultVerificationPassBudget()
	budget.objects = 1
	pass := func(probe func(context.Context) error) (failed bool) {
		now = now.Add(2 * time.Hour)
		for range 10 {
			_, done, _, e := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, budget, probe)
			if e != nil && !errors.Is(e, errInspectionUncertain) {
				t.Fatal(e)
			}
			if done {
				break
			}
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_failed FROM archive`).Scan(&failed)
		}))
		return failed
	}
	if failed := pass(func(context.Context) error { return errInspectionUncertain }); !failed || len(r.leftOut.files) != 1 {
		t.Fatal("not marked", r.leftOut.files)
	}
	good := 0
	for len(r.leftOut.files) > 0 {
		if failed := pass(nil); !failed && len(r.leftOut.files) > 0 {
			t.Fatal("another file ended the mark")
		}
		if good++; good > 10 {
			t.Fatal("the mark never ends")
		}
	}
	if good < 2 {
		t.Fatal("no other file came first", good)
	}
	// After a restart nobody knows which file it was.
	v.write(`UPDATE archive SET verification_failed=1`)
	r.leftOut = leftOutFiles{}
	for passes := 0; r.leftOut.sweep == 0; passes++ {
		if failed := pass(nil); failed != (r.leftOut.sweep == 0) || passes > 12 {
			t.Fatal("a mark of an earlier run", failed, "after", passes)
		}
	}
	recording := verificationKey{verificationClassAudio, v.recording()}
	for range 12 {
		if _, last := r.leftOut.others(recording); last {
			break
		}
		pass(func(context.Context) error { return errInspectionUncertain })
	}
	v.write(`UPDATE podcasts SET held_reason='ancillary-fetch'`)
	for range 9 {
		if failed := pass(nil); !failed {
			t.Fatal("a file that waits ended the mark")
		}
	}
}

// A file whose check has no result is not read again in every round, and the
// others don't wait for it.
func TestUndecidedFileIsReadLessOften(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	v.write(`UPDATE episodes SET checked_at=NULL`)
	v.write(`CREATE TRIGGER failing BEFORE UPDATE OF checked_at ON episodes WHEN new.checked_at IS NOT NULL BEGIN SELECT RAISE(ABORT,'failing'); END`)
	first, tried := 0, 0
	for round := range 5 {
		for at := (catchUpCursor{}); !at.done; {
			next, e := verifyCatchUp(ctx, r, at)
			if e != nil {
				tried++
			}
			at = next
		}
		if round == 0 {
			first = tried
		}
	}
	if first == 0 || tried != first {
		t.Fatal("read", tried, "times, at first", first)
	}
	var p recheckPauses
	key, now := verificationKey{0, "x"}, time.Now()
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour} {
		p.add(key, now)
		if !p.waits(key, now.Add(want-time.Second)) || p.waits(key, now.Add(want)) || p.waits(key, now.Add(-2*time.Hour)) {
			t.Fatal("pause", want)
		}
	}
	if p.end(key); p.waits(key, now) {
		t.Fatal("still waits")
	}
}

// A mark also ends if the first file of every pass waits, and a file that was
// left out stays remembered while it waits itself.
func TestWaitingFileKeepsNoMarkForGood(t *testing.T) {
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	now := time.Now().UTC()
	pass := func(probe func(context.Context) error) (failed bool) {
		now = now.Add(2 * time.Hour)
		if probe == nil {
			v.write(`UPDATE podcasts SET held_reason='ancillary-fetch'`)
		}
		for range 30 {
			_, done, _, e := scheduledVerificationTurnWithProbe(t.Context(), r, time.Hour, now, defaultVerificationPassBudget(), probe)
			if e != nil && !errors.Is(e, errInspectionUncertain) {
				t.Fatal(e)
			}
			probe = nil
			v.write(`UPDATE podcasts SET held_reason=NULL`)
			if done {
				break
			}
		}
		catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT verification_failed FROM archive`).Scan(&failed)
		}))
		return failed
	}
	v.write(`UPDATE archive SET verification_failed=1`)
	for passes := 0; pass(nil); passes++ {
		if passes > 3 {
			t.Fatal("the mark never ends")
		}
	}
	if !pass(func(context.Context) error { return errInspectionUncertain }) {
		t.Fatal("not marked")
	}
	for range 4 {
		if !pass(nil) {
			t.Fatal("a file that waits was forgotten")
		}
	}
}

// At the limit a file only takes the place of the one that is due first.
func TestRecheckPausesAtLimit(t *testing.T) {
	var p recheckPauses
	now := time.Now()
	key := func(n int) verificationKey { return verificationKey{0, fmt.Sprint(n)} }
	for n := range maxRecheckPauses {
		p.add(key(n), now.Add(time.Duration(n)*time.Millisecond))
	}
	p.add(key(7), now)
	if len(p.files) != maxRecheckPauses {
		t.Fatal("an update took a place", len(p.files))
	}
	p.add(key(-1), now)
	if len(p.files) != maxRecheckPauses || p.waits(key(0), now) || !p.waits(key(1), now) || !p.waits(key(7), now) || !p.waits(key(-1), now) {
		t.Fatal("others lost their pause", len(p.files))
	}
}

// In an archive without files the mark of an earlier run ends with a new round.
func TestMarkEndsWithoutFiles(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET verification_failed=1`); return e }))
	now := time.Now().UTC()
	for range 3 {
		now = now.Add(2 * time.Hour)
		for range 10 {
			_, done, _, e := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
			if catMust(t, e); done {
				break
			}
		}
	}
	var failed bool
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_failed FROM archive`).Scan(&failed)
	}))
	if failed {
		t.Fatal("still marked")
	}
}

// Every file that was left out is remembered, however many there are. So one that
// waits afterwards keeps the mark, and it ends when that one was looked at.
func TestManyLeftOutFilesAreRemembered(t *testing.T) {
	var l leftOutFiles
	l.begin(false, true)
	const many = 5000
	key := func(i int) verificationKey { return verificationKey{verificationClassAudio, strconv.Itoa(i)} }
	for i := range many {
		l.pass(key(i))
	}
	waiting := key(many - 1)
	for range 5 {
		if l.settled() {
			t.Fatal("the mark ended")
		}
		l.begin(true, true)
		for i := range many - 1 {
			l.checked(key(i))
		}
		if others, this := l.others(waiting); others || !this {
			t.Fatal("the mark ended")
		}
		l.pass(waiting) // as the verification does with one that has to wait
	}
	if l.checked(waiting); !l.settled() {
		t.Fatal("the mark never ends")
	}
}

// The mark of an earlier run ends although a podcast stays on hold.
func TestEarlierMarkEndsBesideHold(t *testing.T) {
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	now := time.Now().UTC()
	budget := defaultVerificationPassBudget()
	budget.objects = 1
	v.write(`UPDATE podcasts SET held_reason='ancillary-fetch'`)
	turns := func() {
		for range 10 {
			_, done, _, e := scheduledVerificationTurn(t.Context(), r, time.Hour, now, budget)
			if catMust(t, e); done {
				break
			}
		}
	}
	turns()
	// The restart is in the middle of a round.
	v.write(`UPDATE archive SET verification_failed=1,verification_wrapped=0,verification_class=0,verification_cursor='',verification_cover_podcast_cursor='',verification_cover_claim_cursor='',verification_companion_cursor=''`)
	r.leftOut = leftOutFiles{}
	for range 15 {
		now = now.Add(2 * time.Hour)
		turns()
		var failed bool
		catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT verification_failed FROM archive`).Scan(&failed)
		}))
		if !failed {
			return
		}
	}
	t.Fatal("never ends", r.leftOut.files)
}
