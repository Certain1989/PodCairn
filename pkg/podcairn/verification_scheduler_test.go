package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runScheduledVerification drives the same bounded turn implementation used
// by the live coordinator while preserving the interruption seam of older
// regression fixtures.
func runScheduledVerification(ctx context.Context, r *archiveRoots, interval time.Duration, now time.Time, capBytes int64, yield func() bool) error {
	if interval == 0 {
		return nil
	}
	for turns := 0; turns < 67; turns++ {
		if yield != nil && yield() {
			return nil
		}
		worked, complete, _, err := scheduledVerificationTurn(ctx, r, interval, now, verificationPassBudget{bytes: capBytes, objects: verificationPassObjects, duration: verificationPassDuration})
		if err != nil {
			return err
		}
		if !worked || complete {
			return nil
		}
	}
	return errBudget
}

func TestScheduledVerificationTurnsPersistRotorAndBudgets(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<description>Scheduler note</description>`)
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC).Truncate(time.Millisecond)
	worked, complete, consumed, err := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
	catMust(t, err)
	if !worked || complete || consumed == 0 {
		t.Fatalf("first turn: worked=%t complete=%t bytes=%d", worked, complete, consumed)
	}
	var cursor string
	var class, objects int
	var bytes int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_companion_cursor,verification_class,verification_objects,verification_bytes FROM archive WHERE singleton=1`).Scan(&cursor, &class, &objects, &bytes)
	}))
	if cursor == "" || class != verificationClassAudio || objects != 1 || bytes != consumed {
		t.Fatalf("durable cursor/accounting: %q %d %d %d, want bytes=%d", cursor, class, objects, bytes, consumed)
	}
	worked, complete, _, err = scheduledVerificationTurn(ctx, r, time.Hour, now.Add(time.Second), defaultVerificationPassBudget())
	catMust(t, err)
	if !worked || !complete {
		t.Fatalf("empty remainder did not finish sweep: %t %t", worked, complete)
	}
	due, err := scheduledVerificationDue(ctx, r.catalogue, time.Hour, now.Add(time.Minute))
	catMust(t, err)
	if due {
		t.Fatal("completed sweep became due before the minimum interval")
	}
	due, err = scheduledVerificationDue(ctx, r.catalogue, time.Hour, now.Add(time.Hour))
	catMust(t, err)
	if !due {
		t.Fatal("completed sweep did not become due at interval")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestScheduledVerificationUsesRemainingBytesAcrossObjects(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, "")
	body := []byte("abc")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, asset := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,body,sha256,storage_kind) VALUES(?,?,'notes','inline:synthetic','text/plain','en',0,0,'retained',?,?,'inline')`, asset, testPodcastID, body, catalogueDigest(body)); err != nil {
				return err
			}
		}
		return nil
	}))
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: int64(len(body) + 1), objects: 4, duration: time.Minute}
	worked, complete, consumed, err := scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
	catMust(t, err)
	if !worked || complete || consumed != int64(len(body)) {
		t.Fatalf("first bounded object: worked=%t complete=%t consumed=%d", worked, complete, consumed)
	}
	worked, complete, consumed, err = scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
	catMust(t, err)
	if !worked || !complete || consumed != 0 {
		t.Fatalf("remaining-byte deferral: worked=%t complete=%t consumed=%d", worked, complete, consumed)
	}
	var cursor string
	var objects int
	var bytes int64
	var passComplete int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_companion_cursor,verification_objects,verification_bytes,verification_pass_complete FROM archive WHERE singleton=1`).Scan(&cursor, &objects, &bytes, &passComplete)
	}))
	if cursor != strings.Repeat("a", 64) || objects != 1 || bytes != int64(len(body)) || passComplete != 1 {
		t.Fatalf("byte budget crossed or cursor advanced: cursor=%q objects=%d bytes=%d complete=%d", cursor, objects, bytes, passComplete)
	}
}

func TestScheduledVerificationResumesMixedClassesAcrossIntervalsBeyond64(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	raw, err := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, err)
	job, err := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, err)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), job))
	body := []byte("synthetic retained note")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 66; i++ {
			asset := strings.Repeat("0", 60) + fmt.Sprintf("%04x", i+1)
			if _, err := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,body,sha256,storage_kind) VALUES(?,?,?,'notes','inline:synthetic','text/plain','en',0,0,'retained',?,?,'inline')`, asset, testPodcastID, job.id, body, catalogueDigest(body)); err != nil {
				return err
			}
		}
		return nil
	}))
	interval := time.Hour
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: 1 << 20, objects: 1, duration: time.Minute}
	completedPasses := 0
	var firstAudioCheck sql.NullInt64
	for turns := 0; turns < 300; turns++ {
		worked, complete, _, err := scheduledVerificationTurn(ctx, r, interval, now, budget)
		catMust(t, err)
		var verified, wrapped int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_verifications WHERE status='verified'`).Scan(&verified); err != nil {
				return err
			}
			return q.QueryRowContext(ctx, `SELECT verification_wrapped FROM archive WHERE singleton=1`).Scan(&wrapped)
		}))
		var checked sql.NullInt64
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT checked_at FROM episodes WHERE episode_id=?`, job.id).Scan(&checked)
		}))
		if checked.Valid {
			if firstAudioCheck.Valid && checked != firstAudioCheck {
				t.Fatal("already wrapped audio class was verified again during the same sweep")
			}
			firstAudioCheck = checked
		}
		if verified == 66 && wrapped == verificationAllClassesWrapped {
			if !checked.Valid || completedPasses < 60 {
				t.Fatalf("mixed sweep progress: audio_checked=%t completed_passes=%d", checked.Valid, completedPasses)
			}
			return
		}
		if complete {
			completedPasses++
			now = now.Add(interval)
		}
		_ = worked
	}
	t.Fatal("scheduler did not resume and finish the 66-object mixed-class sweep")
}

func TestScheduledVerificationEmptySweepUsesNoMediaReads(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	worked, complete, n, err := scheduledVerificationTurn(ctx, r, time.Hour, now, defaultVerificationPassBudget())
	catMust(t, err)
	if !worked || !complete || n != 0 {
		t.Fatalf("empty sweep: %t %t %d", worked, complete, n)
	}
	var wrapped, objects, passComplete int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_wrapped,verification_objects,verification_pass_complete FROM archive WHERE singleton=1`).Scan(&wrapped, &objects, &passComplete)
	}))
	if wrapped != verificationAllClassesWrapped || passComplete != 1 || objects != 0 {
		t.Fatalf("empty sweep accounting: %d %d %d", wrapped, objects, passComplete)
	}
}

func TestScheduledVerificationBudgetResetKeepsSweepPosition(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC).Truncate(time.Millisecond)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_cursor=?,verification_cover_podcast_cursor=?,verification_cover_claim_cursor=?,verification_companion_cursor=?,verification_class=?,verification_wrapped=?,verification_pass_complete=1,verification_bytes=?,verification_objects=64 WHERE singleton=1`, now.UnixMilli(), testEpisodeID, testPodcastID, "claim", strings.Repeat("a", 64), verificationClassCompanion, 3, verificationPassBytes)
		return err
	}))
	_, _, _, err := scheduledVerificationTurn(ctx, r, time.Hour, now.Add(time.Hour), defaultVerificationPassBudget())
	catMust(t, err)
	var audio, coverPodcast, coverClaim, companion string
	var class, wrapped, complete, objects int
	var bytes int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_cursor,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor,verification_class,verification_wrapped,verification_pass_complete,verification_objects,verification_bytes FROM archive WHERE singleton=1`).Scan(&audio, &coverPodcast, &coverClaim, &companion, &class, &wrapped, &complete, &objects, &bytes)
	}))
	if audio != testEpisodeID || coverPodcast != testPodcastID || coverClaim != "claim" || companion != strings.Repeat("a", 64) {
		t.Fatalf("budget reset discarded sweep position: %q %q %q %q", audio, coverPodcast, coverClaim, companion)
	}
	if class != verificationClassAudio || wrapped != verificationAllClassesWrapped || complete != 1 || objects != 0 || bytes != 0 {
		t.Fatalf("budget reset state: class=%d wrapped=%d complete=%d objects=%d bytes=%d", class, wrapped, complete, objects, bytes)
	}
}

func TestScheduledVerificationStopsAtElapsedBudgetWithoutFailure(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC).Truncate(time.Millisecond)
	started := now.Add(-2 * time.Minute)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_pass_complete=0,verification_failed=0 WHERE singleton=1`, started.UnixMilli())
		return err
	}))
	budget := verificationPassBudget{bytes: 64 << 20, objects: 16, duration: time.Minute}
	worked, complete, consumed, err := scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
	catMust(t, err)
	if !worked || !complete || consumed != 0 {
		t.Fatalf("elapsed pass budget: worked=%t complete=%t bytes=%d", worked, complete, consumed)
	}
	var passComplete, failed int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_pass_complete,verification_failed FROM archive WHERE singleton=1`).Scan(&passComplete, &failed)
	}))
	if passComplete != 1 || failed != 0 {
		t.Fatalf("elapsed budget state: complete=%d failed=%d", passComplete, failed)
	}
}

func TestScheduledVerificationBoundsTurnAtPassDeadline(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<description>Deadline companion</description>`)
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: 64 << 20, objects: 4, duration: time.Minute}
	// Allow the bounded catalogue reads and durable reservation to complete
	// under the race detector. Assert the admitted context's actual deadline,
	// not an assumption that setup can always finish within 100 ms.
	const remaining = 2 * time.Second
	started := now.Add(-budget.duration + remaining)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_pass_complete=0,verification_failed=0 WHERE singleton=1`, started.UnixMilli()))
	}))
	turnStart := time.Now()
	probeRan := false
	worked, complete, _, err := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, budget, func(turnCtx context.Context) error {
		probeRan = true
		deadline, ok := turnCtx.Deadline()
		if !ok || deadline.After(turnStart.Add(remaining+10*time.Millisecond)) {
			t.Errorf("admitted turn exceeded remaining pass deadline: %v", deadline)
		}
		<-turnCtx.Done()
		return turnCtx.Err()
	})
	if !probeRan || !worked || !complete || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline turn: worked=%t complete=%t err=%v", worked, complete, err)
	}
	if time.Since(turnStart) > remaining+2*time.Second {
		t.Fatal("turn exceeded its remaining pass deadline")
	}
	var failed, passComplete, objects int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_failed,verification_pass_complete,verification_objects FROM archive WHERE singleton=1`).Scan(&failed, &passComplete, &objects)
	}))
	if failed != 1 || passComplete != 1 || objects != 1 {
		t.Fatalf("incomplete deadline observation was not charged: failed=%d complete=%d objects=%d", failed, passComplete, objects)
	}
}

// An already exhausted pass must seal without admitting any observation.
func TestScheduledVerificationRefusesExpiredPass(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<description>Expired companion</description>`)
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: 64 << 20, objects: 4, duration: time.Minute}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_pass_complete=0,verification_failed=0 WHERE singleton=1`, now.Add(-budget.duration).UnixMilli()))
	}))
	worked, complete, consumed, err := scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, budget, func(context.Context) error {
		t.Fatal("expired pass admitted an observation")
		return nil
	})
	if err != nil || !worked || !complete || consumed != 0 {
		t.Fatal("expired pass not sealed without observation", worked, complete, consumed, err)
	}
	state, e := readVerificationWindow(ctx, r.catalogue)
	catMust(t, e)
	if !state.complete || state.bytes != 0 || state.objects != 0 {
		t.Fatal("expired pass spent an observation allowance", state)
	}
}

func TestScheduledVerificationChargesCanceledAttemptWithoutFailure(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	r, _ := companionPendingFixture(t, `<description>Cancelled companion</description>`)
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: 64 << 20, objects: 4, duration: time.Minute}
	worked, complete, _, err := scheduledVerificationTurnWithProbe(parent, r, time.Hour, now, budget, func(turnCtx context.Context) error {
		cancel()
		return turnCtx.Err()
	})
	if !worked || complete || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled turn: worked=%t complete=%t err=%v", worked, complete, err)
	}
	var failed, passComplete, objects int
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT verification_failed,verification_pass_complete,verification_objects FROM archive WHERE singleton=1`).Scan(&failed, &passComplete, &objects)
	}))
	if failed != 0 || passComplete != 0 || objects != 1 {
		t.Fatalf("cancelled attempt accounting: failed=%d complete=%d objects=%d", failed, passComplete, objects)
	}
}

func TestScheduledVerificationInterruptedReservationSurvivesReopen(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	body := []byte("synthetic note")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,body,sha256,storage_kind) VALUES(?,?,'notes','inline:synthetic','text/plain','en',0,0,'retained',?,?,'inline')`, strings.Repeat("a", 64), testPodcastID, body, catalogueDigest(body))
		return err
	}))
	budget := verificationPassBudget{bytes: 64, objects: 4, duration: time.Minute}
	now := time.Now().UTC().Truncate(time.Millisecond)
	// Deliberate interruption at the actual pre-read admission boundary,
	// not an observation or a simulated successful verification.
	func() {
		defer func() {
			if recover() != "synthetic interruption" {
				t.Fatal("did not reach reserved attempt")
			}
		}()
		_, _, _, _ = scheduledVerificationTurnWithProbe(ctx, r, time.Hour, now, budget, func(context.Context) error { panic("synthetic interruption") })
	}()
	catMust(t, r.Close())
	r, err := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer r.Close()
	state, err := readVerificationWindow(ctx, r.catalogue)
	catMust(t, err)
	if state.bytes != budget.bytes || state.objects != 1 || state.complete {
		t.Fatalf("reservation was lost after interruption: %+v", state)
	}
	s := newScheduler(ctx, &App{Roots: r})
	s.verifyInterval, s.verifyPassBudget = time.Hour, verificationPassBudget{bytes: 128, objects: 8, duration: time.Minute}
	s.dispatchMedia(nil, mediaWork{verification: true})
	state, err = readVerificationWindow(ctx, r.catalogue)
	catMust(t, err)
	if !state.complete || state.bytes != 64 || state.objects != 1 {
		t.Fatalf("restart refilled a spent interval: %+v", state)
	}
	catalogueCount(t, r.catalogue, "companion_verifications", 0)
	worked, _, _, err := scheduledVerificationTurn(ctx, r, time.Hour, now.Add(time.Hour+time.Millisecond), budget)
	catMust(t, err)
	if !worked {
		t.Fatal("next interval did not resume")
	}
	catalogueCount(t, r.catalogue, "companion_verifications", 1)
}

func TestScheduledVerificationRollbackSealsIncompleteInterval(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<description>Clock rollback note</description>`)
	now := time.Now().UTC().Truncate(time.Millisecond)
	budget := verificationPassBudget{bytes: 64, objects: 4, duration: time.Minute}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_bytes=32,verification_objects=2,verification_pass_complete=0 WHERE singleton=1`, now.Add(time.Hour).UnixMilli()))
	}))
	_, complete, consumed, err := scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
	catMust(t, err)
	state, err := readVerificationWindow(ctx, r.catalogue)
	catMust(t, err)
	if !complete || !state.complete || consumed != 0 || state.bytes != 32 || state.objects != 2 || state.anchor.Int64 != now.UnixMilli() {
		t.Fatalf("rollback replenished incomplete interval: %+v", state)
	}
	catalogueCount(t, r.catalogue, "companion_verifications", 0)
}

// Measure actual checked reads and durable sweep progression with the same
// fixture at two supported object profiles. This is a storage/observation
// fixture, not evidence that the large synthetic bytes are valid media.
func TestScheduledVerificationRepresentativeProfiles(t *testing.T) {
	for _, profile := range []struct {
		objects int
		bytes   int64
	}{{16, 64 << 20}, {64, 128 << 20}} {
		t.Run(fmt.Sprintf("objects-%d", profile.objects), func(t *testing.T) {
			ctx := t.Context()
			r, media := rssScaleArchive(t, 20, 1)
			for _, item := range []struct {
				ordinal int
				size    int
			}{{1, 4 << 20}, {2, 32 << 20}} {
				body := make([]byte, item.size)
				body[0] = byte(item.ordinal)
				body[len(body)-1] = byte(item.ordinal)
				hash := catalogueDigest(body)
				catMust(t, os.WriteFile(filepath.Join(media, "Example", fmt.Sprintf("synthetic-%d.mp3", item.ordinal)), body, os.FileMode(r.permissions.fileMode(false))))
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `UPDATE episodes SET final_sha256=?,final_size=? WHERE podcast_id=? AND ordinal=?`, hash, len(body), testPodcastID, item.ordinal)
					return e
				}))
			}
			var expected int64
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT (SELECT sum(final_size) FROM episodes)+(SELECT sum(size) FROM companion_files)`).Scan(&expected)
			}))
			budget := verificationPassBudget{objects: profile.objects, bytes: profile.bytes, duration: time.Minute}
			now := time.Now().Truncate(time.Millisecond)
			started := time.Now()
			var bytesRead int64
			turns, passes := 0, 0
			for ; turns < 100; turns++ {
				worked, complete, consumed, e := scheduledVerificationTurn(ctx, r, time.Hour, now, budget)
				catMust(t, e)
				if !worked {
					t.Fatal("due turn failed to advance")
				}
				bytesRead += consumed
				var objects, charged int64
				var wrapped int
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT verification_objects,verification_bytes,verification_wrapped FROM archive WHERE singleton=1`).Scan(&objects, &charged, &wrapped)
				}))
				if objects > int64(budget.objects) || charged > budget.bytes {
					t.Fatal("profile exceeded normal envelope", objects, charged)
				}
				if complete {
					passes++
					now = now.Add(time.Hour)
				}
				if wrapped == verificationAllClassesWrapped {
					break
				}
			}
			if turns == 100 || bytesRead != expected {
				t.Fatalf("incomplete/duplicated sweep: turns=%d bytes=%d expected=%d", turns, bytesRead, expected)
			}
			var audio, files int
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE verification_status='verified' AND checked_at IS NOT NULL),(SELECT count(*) FROM companion_file_observations WHERE status='verified')`).Scan(&audio, &files)
			}))
			if audio != 20 || files != 20 {
				t.Fatal("profile did not verify all objects", audio, files)
			}
			t.Logf("checked audio=%d file_companions=%d bytes=%d turns=%d passes=%d elapsed=%s", audio, files, bytesRead, turns+1, passes, time.Since(started))
		})
	}
}

// Files that wait for their turn in a large archive are not overdue, but a
// round that would take longer than allowed still shows.
func TestFreshnessFollowsTheArchive(t *testing.T) {
	const day = 24 * time.Hour
	budget := verificationPassBudget{bytes: defaultVerifyBytes, objects: defaultVerifyObjects, duration: verificationPassDuration}
	for _, v := range []struct {
		name           string
		bytes, objects int64
		interval       time.Duration
		want           time.Duration
	}{
		{"empty", 0, 0, day, 7 * day},
		{"small", 20 << 30, 500, day, 7 * day},
		{"checks turned off", 1 << 50, 1 << 30, 0, 7 * day},
		{"large", 80 * budget.bytes / 4, 20 * int64(budget.objects), day, 51 * day},
		{"large, checked twice a day", 80 * budget.bytes / 4, 20 * int64(budget.objects), day / 2, 26 * day},
		{"too large for the limits", 1 << 60, 1, day, 90 * day},
	} {
		if got := freshnessFor(v.bytes, v.objects, v.interval, budget); got != v.want {
			t.Errorf("%s: %v days, want %v", v.name, got/day, v.want/day)
		}
	}
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	if c.freshness() != verificationFreshness {
		t.Fatal("unmeasured", c.freshness())
	}
	app.scheduler.verifyInterval = 10 * day
	catMust(t, app.scheduler.measureFreshness(t.Context()))
	if c.freshness() != 10*day {
		t.Fatal("measured", c.freshness()/day)
	}
}
