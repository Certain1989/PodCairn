package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecoveryResolvedStagingObservation(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	a := filepath.Join(media, archivePrivate, archiveStaging, "unowned-a")
	b := filepath.Join(media, archivePrivate, archiveStaging, "unowned-b")
	catMust(t, os.WriteFile(a, []byte("a"), 0600))
	catMust(t, os.WriteFile(b, []byte("b"), 0600))
	catMust(t, inventoryStagingHolds(ctx, r))
	catalogueCount(t, r.catalogue, "staging_holds", 2)
	catMust(t, os.Remove(a)) // external resolution, not service deletion
	for range 3 {
		catMust(t, inventoryStagingHolds(ctx, r))
		catalogueCount(t, r.catalogue, "staging_holds", 1)
	}
	data, e := os.ReadFile(b)
	catMust(t, e)
	if string(data) != "b" {
		t.Fatal("unowned bytes changed")
	}
	catMust(t, os.Remove(b))
	catMust(t, inventoryStagingHolds(ctx, r))
	catalogueCount(t, r.catalogue, "staging_holds", 0)
}

func TestRecoveryFolderAvailability(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	folder := filepath.Join(media, "Example")
	moved := filepath.Join(media, "temporary-unavailable")
	catMust(t, os.Rename(folder, moved))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if !m.Invalid {
		t.Fatal("missing folder not held")
	}
	catMust(t, os.Rename(moved, folder))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if m.Invalid {
		t.Fatal("restored folder still held")
	}
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), job))
	b, e := os.ReadFile(filepath.Join(folder, "retained.mp3"))
	catMust(t, e)
	if string(b) != "retained bytes" {
		t.Fatal("unowned bytes changed")
	}
}

func TestRecoveryApprovedDeletion(t *testing.T) {
	ctx := context.Background()
	r, config, media, id, gen := deletionFixture(t)
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	interrupted := errors.New("test interruption")
	_, e := processDeletion(ctx, r, id, func(s string) error {
		if s == "deletion-unlinked" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	plan, e := loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	defer plan.close()
	unknown := filepath.Join(media, plan.folder, "foreign.txt")
	catMust(t, os.WriteFile(unknown, []byte("preserve"), 0600))
	_, e = processDeletion(ctx, r, id, nil)
	if !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("foreign file not held", e)
	}
	_, e = processDeletion(ctx, r, id, nil)
	if e == nil {
		t.Fatal("unsafe retry accepted")
	}
	b, e := os.ReadFile(unknown)
	catMust(t, e)
	if string(b) != "preserve" {
		t.Fatal("foreign file changed")
	}
	catMust(t, r.Close())
	catMust(t, os.Remove(unknown))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("approved deletion did not recover")
	}
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
}

func TestRecoveryRetryAfterBounded(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status int
		value  string
		want   time.Duration
	}{
		{429, "120", 2 * time.Minute}, {503, "999999999", time.Hour}, {503, now.Add(10 * time.Minute).Format(http.TimeFormat), 10 * time.Minute}, {429, "invalid", 0}, {404, "120", 0},
	} {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": []string{tc.value}}}
		got := retryAfter(resp, now)
		if tc.want == 0 {
			if !got.IsZero() {
				t.Fatal(got)
			}
		} else if got.Sub(now) != tc.want {
			t.Fatal(got, tc.want)
		}
	}
}

func TestRecoveryArchivedAlias(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	var name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, "SELECT exact_name FROM path_claims WHERE episode_id=?", j.id).Scan(&name)
	}))
	alias := filepath.Join(media, "Example", name+".mp3") // replaced below with same stem, different extension
	alias = filepath.Join(media, "Example", name[:len(name)-4]+".ogg")
	catMust(t, os.WriteFile(alias, []byte("foreign"), 0600))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catalogueCount(t, r.catalogue, "path_aliases", 1)
	catMust(t, os.Remove(alias))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catalogueCount(t, r.catalogue, "path_aliases", 0)
	status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, j.id, verificationPassBytes)
	catMust(t, e)
	if status != "verified" {
		t.Fatal(status)
	}
}
