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
