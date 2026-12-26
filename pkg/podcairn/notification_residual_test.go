package podcairn

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNotificationRetainedIntegrityPositiveRecovery(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	c := r.catalogue
	now := time.Now()
	check := func(want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, c, testPodcastID, "integrity", now); got != want {
			t.Fatalf("integrity: got %+v want %+v", got, want)
		}
	}
	path := filepath.Join(media, "Example", testFinalName)
	verify := func(want string) {
		t.Helper()
		got, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, testEpisodeID, maxEpisodeBytes)
		catMust(t, e)
		if got != want {
			t.Fatalf("verification got %q want %q", got, want)
		}
	}
	verify("verified")
	check(notificationHealthy)
	catMust(t, os.Remove(path))
	verify("missing")
	check(notificationImpaired(2, 1))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET paused=1 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	check(notificationImpaired(2, 1))
	catMust(t, os.WriteFile(path, data, 0640))
	check(notificationImpaired(2, 1))
	verify("verified")
	check(notificationHealthy)
}

func TestNotificationScheduledSnapshotEvidence(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	now := time.Now().UTC()
	s := newSnapshotScheduler(ctx, r, filepath.Join(t.TempDir(), "missing"), false)
	defer func() { cancel(); s.wg.Wait() }()
	check := func(want notificationObservation) {
		t.Helper()
		var got notificationObservation
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return readGlobalNotificationEvidence(ctx, q, storageNotificationSnapshot{}, notificationUnknown, false, func(_, rule string, o notificationObservation) error {
				if rule == "snapshot" {
					got = o
				}
				return nil
			})
		}))
		if got != want {
			t.Fatalf("snapshot got %+v want %+v", got, want)
		}
	}
	check(notificationSuppressed)
	p := defaultSnapshotPolicy()
	p.Enabled = true
	catMust(t, s.configure(ctx, p, now, currentSnapshotPolicyToken(t, r.catalogue)))
	check(notificationUnknown)
	due := now.Add(24 * time.Hour)
	ok, e := s.start(ctx, due, false)
	catMust(t, e)
	if !ok {
		t.Fatal("scheduled failure not admitted")
	}
	s.wg.Wait()
	check(notificationImpaired(1, 1))
	s.path = privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	// A manual success cannot clear a scheduled failure.
	ok, e = s.start(ctx, due.Add(time.Minute), true)
	catMust(t, e)
	if !ok {
		t.Fatal("manual backup not admitted")
	}
	s.wg.Wait()
	check(notificationImpaired(1, 1))
	ok, e = s.start(ctx, due.Add(24*time.Hour), false)
	catMust(t, e)
	if !ok {
		t.Fatal("scheduled recovery not admitted")
	}
	s.wg.Wait()
	check(notificationHealthy)
	// An older copy that must stay does not turn a verified backup into a failure.
	catMust(t, os.Mkdir(filepath.Join(s.path, catalogueSnapshotDir, "pending-0123456789abcdef0123456789abcdef"), 0700))
	ok, e = s.start(ctx, due.Add(48*time.Hour), false)
	catMust(t, e)
	if !ok {
		t.Fatal("scheduled backup not admitted")
	}
	s.wg.Wait()
	state, e := loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if state.Result != "retention-incomplete" {
		t.Fatal("kept copy not reported", state.Result)
	}
	check(notificationHealthy)
	p.Enabled = false
	catMust(t, s.configure(ctx, p, due.Add(49*time.Hour), currentSnapshotPolicyToken(t, r.catalogue)))
	check(notificationSuppressed)
}
