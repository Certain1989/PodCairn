package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestCatalogueRetryMillisecondDeadline(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// The next deadline falls strictly between two integer milliseconds.
	now := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	due := now.Add(time.Minute)
	stored := due.Truncate(time.Millisecond).Add(time.Millisecond)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return writeRetry(ctx, tx, testPodcastID, "server", retryState{1, due}) }))
	_, shared, e := nativeRetryPair(ctx, r.catalogue, testPodcastID, "feed", now)
	catMust(t, e)
	if !shared.next.Equal(stored) {
		t.Fatalf("deadline lost precision: %v != %v", shared.next, stored)
	}
	for _, early := range []time.Time{due.Add(-time.Nanosecond), due, stored.Add(-time.Nanosecond)} {
		if e = nativeRetryGate(ctx, r.catalogue, testPodcastID, "media", early); !errors.Is(e, errUpstreamDeferred) {
			t.Fatalf("early retry admitted: %v %v", early, e)
		}
	}
	catMust(t, nativeRetryGate(ctx, r.catalogue, testPodcastID, "media", stored))
	if catalogueDeadline(stored) != stored.UnixMilli() {
		t.Fatal("exact millisecond unnecessarily extended")
	}
	// A backward clock adjustment clamps the deadline once, without sliding it.
	backward := now.Add(-2 * time.Hour)
	_, shared, e = nativeRetryPair(ctx, r.catalogue, testPodcastID, "feed", backward)
	catMust(t, e)
	expected := time.UnixMilli(catalogueDeadline(backward.Add(time.Hour)))
	if !shared.next.Equal(expected) {
		t.Fatal("clock clamp lost deadline", shared.next, expected)
	}
	_, again, e := nativeRetryPair(ctx, r.catalogue, testPodcastID, "feed", backward.Add(time.Minute))
	catMust(t, e)
	if !again.next.Equal(expected) {
		t.Fatal("clock clamp slid", again.next, expected)
	}
}

func TestCatalogueObservationMillisecondBoundary(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	now := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	cutoff := catalogueDeadline(now.Add(-verificationFreshness))
	if !catalogueTime(sql.NullInt64{}).IsZero() || !catalogueTime(sql.NullInt64{Valid: true}).Equal(time.UnixMilli(0)) {
		t.Fatal("absent observation confused with epoch")
	}
	for _, bad := range []any{"2026-01-02T00:00:00Z", -1, int64(253402300800000)} {
		if e := r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec("UPDATE episodes SET checked_at=?", bad); return e }); e == nil {
			t.Fatalf("invalid observation accepted: %v", bad)
		}
	}
	for _, c := range []struct {
		stamp any
		want  string
	}{{nil, "Unchecked"}, {cutoff - 1, "Stale"}, {cutoff, "Verified"}, {now.UnixMilli(), "Verified"}, {now.UnixMilli() + 1, "Stale"}} {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec("UPDATE episodes SET checked_at=?,verification_status='verified'", c.stamp)
			return e
		}))
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var got string
			if e := q.QueryRowContext(ctx, `SELECT `+integrityBucket()+integrityFrom, cutoff, now.UnixMilli(), testPodcastID).Scan(&got); e != nil {
				return e
			}
			if got != c.want {
				t.Fatalf("observation %v classified %q, want %q", c.stamp, got, c.want)
			}
			return nil
		}))
	}
}

func TestRepairExpiryMillisecondBoundary(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	actual := now.Add(repairPreviewLifetime)
	expiry := sql.NullInt64{Int64: actual.UnixMilli(), Valid: true}
	stored := catalogueTime(expiry)
	if stored.After(actual) || repairExpiryValid(sql.NullInt64{}, now) || repairExpiryValid(expiry, stored.Add(-repairPreviewLifetime-time.Nanosecond)) || !repairExpiryValid(expiry, stored.Add(-repairPreviewLifetime)) || !repairExpiryValid(expiry, stored.Add(-time.Nanosecond)) || repairExpiryValid(expiry, stored) || repairExpiryValid(expiry, actual) {
		t.Fatal("repair authorization expiry boundary incorrect")
	}
}
