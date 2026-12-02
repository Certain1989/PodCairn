package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func foreignInventoryNames() []string {
	return []string{`foreign\name`, "foreign-\xff", "foreign-\xfe"}
}

func putForeignInventoryNames(t *testing.T, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		catMust(t, os.WriteFile(filepath.Join(dir, name), []byte("unknown synthetic bytes"), 0600))
	}
}

func TestForeignScratchInventoryMigrationAndRecovery(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{2, 3, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			cfg, _, _, historical := v2StartupFixture(t)
			r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			if version >= 3 {
				catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV3))
			}
			if version >= 4 {
				catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV4))
			}
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE episodes SET current_locator='https://example.invalid/audio',locator_source_generation=0`)
				return e
			}))
			id, e := beginAcquisition(ctx, r.catalogue, testEpisodeID, 0, 0)
			catMust(t, e)
			data := syntheticPrepared(t, r, id)
			dir := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging)
			names := foreignInventoryNames()
			putForeignInventoryNames(t, dir, names)
			catMust(t, r.Close())
			r, _, e = openStartupArchive(ctx, cfg, false, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			phase, hash := acquisitionState(t, r)
			if phase != "archived" || hash != catalogueDigest(data) {
				t.Fatal(phase, hash)
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "staging_holds", 3)
			repairBytes(t, historical, []byte("synthetic archived bytes"))
			for i, name := range names {
				repairBytes(t, filepath.Join(dir, name), []byte("unknown synthetic bytes"))
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					var n int
					e := q.QueryRowContext(ctx, `SELECT count(*) FROM staging_holds WHERE basename=? AND reason='unknown-scratch'`, opaqueInventoryName(name)).Scan(&n)
					if e == nil && n != 1 {
						t.Fatal("opaque reservation missing")
					}
					return e
				}))
				catMust(t, os.Remove(filepath.Join(dir, name)))
				catMust(t, inventoryStagingHolds(ctx, r))
				catalogueCount(t, r.catalogue, "staging_holds", len(names)-i-1)
			}
		})
	}
}

func TestForeignMediaInventoryProgressAndStemProtection(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 2)
	folder := filepath.Join(media, "Example")
	names := foreignInventoryNames()
	putForeignInventoryNames(t, media, names)
	putForeignInventoryNames(t, folder, names)
	catMust(t, inventoryRootClaims(ctx, r))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catalogueCount(t, r.catalogue, "folder_claims", 4)
	catalogueCount(t, r.catalogue, "path_aliases", 3)
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	}
	var id, name, hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.episode_id,n.exact_name,e.final_sha256 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id ORDER BY e.ordinal LIMIT 1`).Scan(&id, &name, &hash)
	}))
	original, e := os.ReadFile(filepath.Join(folder, name))
	catMust(t, e)
	if catalogueDigest(original) != hash {
		t.Fatal("wrong original digest")
	}
	for _, suffix := range []string{`.\foreign`, ".\xff"} {
		alias := strings.TrimSuffix(name, filepath.Ext(name)) + suffix
		putForeignInventoryNames(t, folder, []string{alias})
		catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
		status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, id, maxEpisodeBytes)
		catMust(t, e)
		if status != "ambiguous" {
			t.Fatal(status)
		}
		repairBytes(t, filepath.Join(folder, name), original)
		repairBytes(t, filepath.Join(folder, alias), []byte("unknown synthetic bytes"))
		catMust(t, os.Remove(filepath.Join(folder, alias)))
		catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
		status, _, e = verifyCatalogueEpisode(ctx, r, testPodcastID, id, maxEpisodeBytes)
		catMust(t, e)
		if status != "verified" {
			t.Fatal(status)
		}
	}
	for i, name := range names {
		for _, dir := range []string{media, folder} {
			repairBytes(t, filepath.Join(dir, name), []byte("unknown synthetic bytes"))
			catMust(t, os.Remove(filepath.Join(dir, name)))
		}
		catMust(t, inventoryRootClaims(ctx, r))
		catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
		catalogueCount(t, r.catalogue, "folder_claims", len(names)-i)
		catalogueCount(t, r.catalogue, "path_aliases", len(names)-i-1)
	}
	repairBytes(t, filepath.Join(folder, name), original)
	repairBytes(t, filepath.Join(folder, "retained.mp3"), []byte("retained bytes"))
}

func TestForeignMediaBlocksWholeFolderDeletion(t *testing.T) {
	ctx := context.Background()
	r, _, media, id, gen := deletionFixture(t)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	dir := filepath.Join(media, folder)
	names := foreignInventoryNames()
	putForeignInventoryNames(t, dir, names)
	catMust(t, inventoryPodcastClaims(ctx, r, id))
	if e = beginDeletion(ctx, r, id, gen, 2); e == nil {
		t.Fatal("unknown bytes authorized for deletion")
	}
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
	for _, name := range names {
		repairBytes(t, filepath.Join(dir, name), []byte("unknown synthetic bytes"))
		catMust(t, os.Remove(filepath.Join(dir, name)))
	}
	catMust(t, inventoryPodcastClaims(ctx, r, id))
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("approved deletion did not recover")
	}
}

// Exercise real directories beyond the former entry limit. Complete namespace
// scans must preserve unknown evidence without stranding unrelated exact work.
// Keep the three independent, equally mandatory large-directory fixtures
// separately schedulable by the race matrix; no reduction in entry counts.
func TestForeignPodcastDirectoryInventoryBudgetScope(t *testing.T) {
	foreignDirectoryInventoryBudgetScope(t, "podcast")
}

func TestForeignStagingDirectoryInventoryBudgetScope(t *testing.T) {
	foreignDirectoryInventoryBudgetScope(t, "staging")
}

func TestForeignRootDirectoryInventoryBudgetScope(t *testing.T) {
	foreignDirectoryInventoryBudgetScope(t, "root")
}

func foreignDirectoryInventoryBudgetScope(t *testing.T, scope string) {
	t.Helper()
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	dir := media
	if scope == "staging" {
		dir = filepath.Join(media, archivePrivate, archiveStaging)
	}
	if scope == "podcast" {
		dir = filepath.Join(media, "Overflow")
		catMust(t, os.Mkdir(dir, 0750))
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,'Overflow','overflow','https://overflow.invalid/feed')`, testIntentID); e != nil {
				return e
			}
			_, e := tx.Exec(`INSERT INTO folder_claims VALUES('overflow','Overflow',?,'owned')`, testIntentID)
			return e
		}))
	}
	for i := 0; i <= maxDirectoryEntries; i++ {
		f, e := os.Create(filepath.Join(dir, fmt.Sprintf("foreign-%05d", i)))
		catMust(t, e)
		catMust(t, f.Close())
	}
	switch scope {
	case "staging":
		catMust(t, inventoryStagingHolds(ctx, r))
		catalogueCount(t, r.catalogue, "staging_holds", maxDirectoryEntries+1)
		catMust(t, recoverAcquisitions(ctx, r))
	case "root":
		catMust(t, inventoryRootClaims(ctx, r))
		if r.rootInventoryIncomplete.Load() {
			t.Fatal("complete root scan marked incomplete")
		}
		catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		if m.Invalid {
			t.Fatal("complete exact folder scan held by unrelated inventory limit")
		}
		// The complete paged scan must still reject an actual alias.
		alias := filepath.Join(media, "EXAMPLE")
		catMust(t, os.Mkdir(alias, 0750))
		catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
		m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		if !m.Invalid {
			t.Fatal("actual root alias authorized")
		}
		catMust(t, os.Remove(alias))
	case "podcast":
		catMust(t, inventoryPodcastClaims(ctx, r, testIntentID))
		m, e := loadCatalogueMeta(ctx, r.catalogue, testIntentID)
		catMust(t, e)
		if m.Invalid {
			t.Fatal("large complete namespace held")
		}
		var unknown int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM path_claims WHERE podcast_id=? AND reason='unknown'`, testIntentID).Scan(&unknown)
		}))
		if unknown != maxDirectoryEntries+1 {
			t.Fatal("unknown names lost", unknown)
		}
		catMust(t, recoverAcquisitions(ctx, r))
	}
	if scope == "staging" {
		w := httptest.NewRecorder()
		(&App{Roots: r}).handleHealthz(w, httptest.NewRequest("GET", "/healthz", nil))
		if r.stagingInventoryIncomplete.Load() || !strings.Contains(w.Body.String(), `"status":"degraded"`) {
			t.Fatal("complete inventory failed to report unknown scratch", w.Body.String())
		}
	}
	if scope != "root" {
		phase, hash := acquisitionState(t, r)
		if phase != "archived" || hash != catalogueDigest(data) {
			t.Fatal(phase, hash)
		}
	}
	for i := 0; i <= maxDirectoryEntries; i++ {
		catMust(t, os.Remove(filepath.Join(dir, fmt.Sprintf("foreign-%05d", i))))
	}
	catMust(t, inventoryRootClaims(ctx, r))
	catMust(t, inventoryStagingHolds(ctx, r))
	if r.rootInventoryIncomplete.Load() || r.stagingInventoryIncomplete.Load() {
		t.Fatal("resolved inventory diagnostic retained")
	}
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	if scope == "podcast" {
		catMust(t, inventoryPodcastClaims(ctx, r, testIntentID))
		m, e := loadCatalogueMeta(ctx, r.catalogue, testIntentID)
		catMust(t, e)
		if m.Invalid {
			t.Fatal("removed budget obstruction still held")
		}
	}
	catMust(t, recoverAcquisitions(ctx, r))
	phase, hash := acquisitionState(t, r)
	if phase != "archived" || hash != catalogueDigest(data) {
		t.Fatal(phase, hash)
	}
}
