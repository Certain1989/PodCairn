package podcairn

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// The number beside Problems must not vanish while the catalogue is busy.
func TestOwnerCountKeepsLastNumber(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	app := &App{Roots: r}
	app.ownerCount.Store(3)
	r.catalogue.mu.Lock()
	n := app.needsOwner(t.Context())
	r.catalogue.mu.Unlock()
	if n != 3 {
		t.Fatalf("busy catalogue: got %d, want the last known 3", n)
	}
	if n = app.needsOwner(t.Context()); n != 0 || app.ownerCount.Load() != 0 {
		t.Fatalf("answer of the catalogue ignored: %d", n)
	}
}

// Pages address a cover by its content, so that they show a replaced one.
func TestCoverVersionFollowsContent(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	var version [2]string
	for i, hash := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		// Only what a page reads is under test, so the write skips the checks.
		conn, e := r.catalogue.db.Conn(t.Context())
		catMust(t, e)
		_, e = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF; DELETE FROM artwork_evidence; INSERT INTO artwork_evidence(podcast_id,claim_key,sha256,size) VALUES(?,'cover.jpg',?,1)`, testPodcastID, hash)
		catMust(t, e)
		catMust(t, conn.Close())
		catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			m, e := managementMeta(context.Background(), q, testPodcastID)
			version[i] = m.CoverVersion
			return e
		}))
	}
	if version[0] != strings.Repeat("a", 12) || version[1] != strings.Repeat("b", 12) {
		t.Fatal("cover version does not follow the content", version)
	}
}

// The page of an action follows it until it has ended.
func TestJobPageFollowsUntilTheEnd(t *testing.T) {
	for state, live := range map[string]bool{"queued": true, "running": true, deletionContinues: true, deletionProgress(false, 1, 2): true, "complete": false, "failed": false, deletionStopped: false} {
		if got := jobLiveView(state).LiveSeconds > 0; got != live {
			t.Errorf("%s: follows=%t", state, got)
		}
	}
}
