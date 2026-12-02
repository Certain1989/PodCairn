package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func deletionFixture(t *testing.T) (*archiveRoots, string, string, string, uint64) {
	t.Helper()
	return deletionFixtureVersion(t, catalogueVersion)
}
func deletionFixtureVersion(t *testing.T, version int) (*archiveRoots, string, string, string, uint64) {
	t.Helper()
	ctx := context.Background()
	r, config, media := syntheticArchiveVersion(t, version)
	var count atomic.Int32
	count.Store(2)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	}
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(anchorDir(r.media)))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "artwork_evidence", 1)
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	return r, config, media, id, m.Generation
}
func TestDeletionOwnedArchiveAndUnknownRefusal(t *testing.T) {
	ctx := context.Background()
	r, _, media, id, gen := deletionFixture(t)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if e = beginDeletion(ctx, r, id, gen-1, 2); !errors.Is(e, errSettings) {
		t.Fatal("stale generation", e)
	}
	if e = beginDeletion(ctx, r, id, gen, 1); !errors.Is(e, errSettings) {
		t.Fatal("wrong count", e)
	}
	foreign := filepath.Join(media, folder, "unowned.txt")
	catMust(t, os.WriteFile(foreign, []byte("preserve"), 0600))
	if e = beginDeletion(ctx, r, id, gen, 2); e == nil {
		t.Fatal("unknown file accepted")
	}
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
	b, e := os.ReadFile(foreign)
	catMust(t, e)
	if string(b) != "preserve" {
		t.Fatal("unknown changed")
	}
	catMust(t, os.Remove(foreign))
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	catalogueCount(t, r.catalogue, "deletion_files", 3)
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM path_claims WHERE podcast_id=? AND reason='owned'`, id)
		return e
	}); e == nil {
		t.Fatal("unapproved claim removal")
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM deletion_files WHERE podcast_id=?`, id); return e }); e == nil {
		t.Fatal("journal removal")
	}
	_, e = buildCatalogueOPML(ctx, r.catalogue)
	catMust(t, e)
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("not complete")
	}
	for _, table := range []string{"podcasts", "episodes", "path_claims", "artwork_evidence", "deletion_intents", "deletion_files"} {
		catalogueCount(t, r.catalogue, table, 0)
	}
	if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
		t.Fatal("deleted podcast directory remains", e)
	}
	catalogueCount(t, r.catalogue, "folder_claims", 0)
}
func TestDeletionInterruptionRecovery(t *testing.T) {
	for _, step := range []string{"deletion-unlinking", "deletion-unlinked", "deletion-dir-synced", "deletion-folder-ready", "deletion-folder-removed", "deletion-root-synced"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			r, config, media, id, gen := deletionFixture(t)
			folder, e := catalogueFolder(ctx, r.catalogue, id)
			catMust(t, e)
			catMust(t, beginDeletion(ctx, r, id, gen, 2))
			interrupted := errors.New("interrupted")
			done, e := processDeletion(ctx, r, id, func(s string) error {
				if s == step {
					return interrupted
				}
				return nil
			})
			if done || !errors.Is(e, interrupted) {
				t.Fatal("not interrupted", e)
			}
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			done, e = processDeletion(ctx, r, id, nil)
			catMust(t, e)
			if !done {
				t.Fatal("recovery incomplete")
			}
			catalogueCount(t, r.catalogue, "deletion_intents", 0)
			catalogueCount(t, r.catalogue, "podcasts", 0)
			catalogueCount(t, r.catalogue, "folder_claims", 0)
			if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
				t.Fatal("recovery retained directory", e)
			}
		})
	}
}
func TestDeletionChangedFileHeld(t *testing.T) {
	ctx := context.Background()
	r, _, media, id, gen := deletionFixture(t)
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	p, e := loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	var name string
	catMust(t, p.index.QueryRowContext(ctx, `SELECT name FROM planned ORDER BY key LIMIT 1`).Scan(&name))
	p.close()
	path := filepath.Join(media, p.folder, name)
	b, e := os.ReadFile(path)
	catMust(t, e)
	b[0] ^= 1
	catMust(t, os.WriteFile(path, b, 0640))
	done, e := processDeletion(ctx, r, id, nil)
	if done || !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("changed bytes not held", e)
	}
	p, e = loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	if p.held == "" {
		t.Fatal("hold not durable")
	}
	catMust(t, p.each(ctx, true, func(f deletionFile) error { _, e := os.Stat(filepath.Join(media, p.folder, f.name)); return e }))
	p.close()
}
func TestDeletionRestoreJournalHeld(t *testing.T) {
	ctx := context.Background()
	r, config, media, id, gen := deletionFixture(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	catMust(t, r.Close())
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		root := t.TempDir()
		cfg.ConfigDir = privateTestDir(t, filepath.Join(root, "config"))
		cfg.MediaDir = privateTestDir(t, filepath.Join(root, "media"))
		catMust(t, restoreArchiveMode(ctx, cfg, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
		catMust(t, e)
		p, e := loadDeletionPlan(ctx, rest.catalogue, id)
		catMust(t, e)
		if p.held != "restored-identity-unverified" {
			t.Fatal("restored plan not held", p.held)
		}
		if _, e = nextDeletion(ctx, rest.catalogue); !errors.Is(e, sql.ErrNoRows) {
			t.Fatal("restored deletion runnable", e)
		}
		catMust(t, p.each(ctx, true, func(f deletionFile) error { _, e := os.Stat(filepath.Join(cfg.MediaDir, p.folder, f.name)); return e }))
		p.close()
		catMust(t, rest.Close())
	}
}
func TestExplicitCatalogueUpgradePreservesV2(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	id := r.id
	catMust(t, r.catalogue.Close())
	r.catalogue = nil
	catMust(t, os.Remove(filepath.Join(config, catalogueName)))
	c, e := initCatalogueVersion(ctx, r.config, id, 2)
	catMust(t, e)
	r.catalogue = c
	catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET state='active'`); return e }))
	seedCatalogue(t, c)
	view, e := summarizeCatalogue(ctx, c, testPodcastID, true)
	catMust(t, e)
	if !strings.Contains(view.deletionBlock, "Catalogue version 2") {
		t.Fatal("missing version-specific deletion explanation")
	}
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	path := filepath.Join(media, "Example", "retained.mp3")
	catMust(t, os.WriteFile(path, []byte("preserve"), 0640))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	if r.catalogue.version != 2 {
		t.Fatal("automatic upgrade")
	}
	catMust(t, r.Close())
	cfg := Config{ConfigDir: config, MediaDir: media}
	catMust(t, upgradeCatalogue(ctx, cfg, false))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	if r.catalogue.version != catalogueVersion || r.id != id {
		t.Fatal("upgrade binding")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	b, e := os.ReadFile(path)
	catMust(t, e)
	if string(b) != "preserve" {
		t.Fatal("media changed")
	}
}

func TestDeletionManagementAuthorization(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	path := "/podcasts/" + publicID(testPodcastID) + "/delete"
	if w := request(h, protectedRequest("GET", path, nil)); w.Code != 405 {
		t.Fatalf("delete GET status %d", w.Code)
	}
	if w := request(h, protectedRequest("POST", path, nil)); w.Code != 403 {
		t.Fatalf("delete missing session status %d", w.Code)
	}
	if w := request(h, postRequest(path, s, nil)); w.Code != 400 {
		t.Fatalf("delete without explicit confirmation status %d", w.Code)
	}
	m, e := loadCatalogueMeta(context.Background(), app.Roots.catalogue, testPodcastID)
	catMust(t, e)
	v := url.Values{"confirm": {"DELETE"}, "generation": {strconv.FormatUint(m.Generation, 10)}, "owned": {"0"}}
	r := postRequest(path, s, v)
	r.Header.Set("Origin", "https://other.invalid")
	if w := request(h, r); w.Code != 403 {
		t.Fatalf("delete wrong origin status %d", w.Code)
	}
	if w := request(h, postRequest(path, s, v)); w.Code != 409 {
		t.Fatalf("delete active subscription status %d", w.Code)
	}
	if len(app.scheduler.queue) != 0 {
		t.Fatal("denied deletion was queued")
	}
	catalogueCount(t, app.Roots.catalogue, "deletion_intents", 0)
}

func TestDeletionReleasesDirectoryForResubscription(t *testing.T) {
	ctx := context.Background()
	r, _, media, id, gen := deletionFixture(t)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("not deleted")
	}
	var count atomic.Int32
	count.Store(2)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	newID, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	got, e := catalogueFolder(ctx, r.catalogue, newID)
	catMust(t, e)
	if newID == id || got != folder {
		t.Fatal("folder name not reusable")
	}
	if st, e := os.Stat(filepath.Join(media, folder)); e != nil || !st.IsDir() {
		t.Fatal("new folder unavailable", e)
	}
	// Full deletion of a never-acquired subscription also removes its folder.
	m, e := loadCatalogueMeta(ctx, r.catalogue, newID)
	catMust(t, e)
	catMust(t, beginConfirmedDeletion(ctx, r, newID, m.Generation, 0, true))
	done, e = processDeletion(ctx, r, newID, nil)
	catMust(t, e)
	if !done {
		t.Fatal("empty podcast not deleted")
	}
	if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
		t.Fatal("empty directory retained", e)
	}
	catalogueCount(t, r.catalogue, "folder_claims", 0)
}

func TestDeletionFolderCleanupPreservesUnexpectedEntries(t *testing.T) {
	for _, scenario := range []string{"new-file", "replacement", "portable-alias", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, _, media, id, gen := deletionFixture(t)
			folder, e := catalogueFolder(ctx, r.catalogue, id)
			catMust(t, e)
			path := filepath.Join(media, folder)
			catMust(t, beginDeletion(ctx, r, id, gen, 2))
			interrupted := errors.New("interrupted")
			done, e := processDeletion(ctx, r, id, func(step string) error {
				if step == "deletion-folder-ready" {
					return interrupted
				}
				return nil
			})
			if done || !errors.Is(e, interrupted) {
				t.Fatal("folder cleanup not interrupted", e)
			}
			p, e := loadDeletionPlan(ctx, r.catalogue, id)
			catMust(t, e)
			p.close()
			if p.phase != "catalogue" || p.held != "" {
				t.Fatal("unexpected journal state")
			}
			preserved := path
			switch scenario {
			case "new-file":
				preserved = filepath.Join(path, "unowned.txt")
				catMust(t, os.WriteFile(preserved, []byte("keep"), 0600))
			case "replacement":
				catMust(t, os.Rename(path, filepath.Join(media, "original")))
				catMust(t, os.Mkdir(path, 0750))
			case "portable-alias":
				preserved = filepath.Join(media, strings.ToUpper(folder))
				catMust(t, os.Rename(path, preserved))
			case "symlink":
				catMust(t, os.Rename(path, filepath.Join(media, "original")))
				catMust(t, os.Symlink("original", path))
			}
			done, e = processDeletion(ctx, r, id, nil)
			if done || !errors.Is(e, errAcquisitionHeld) {
				t.Fatal("unexpected entry not held", e)
			}
			if _, e = os.Lstat(preserved); e != nil {
				t.Fatal("unexpected entry removed", e)
			}
			if scenario == "new-file" {
				b, e := os.ReadFile(preserved)
				catMust(t, e)
				if string(b) != "keep" {
					t.Fatal("foreign bytes changed")
				}
			}
			catalogueCount(t, r.catalogue, "folder_claims", 1)
			catalogueCount(t, r.catalogue, "podcasts", 1)
			p, e = loadDeletionPlan(ctx, r.catalogue, id)
			catMust(t, e)
			p.close()
			if p.held == "" {
				t.Fatal("hold not durable")
			}
		})
	}
}

func TestDeletionBeyondHistoricalDirectoryLimit(t *testing.T) {
	if os.Getenv("PODCAIRN_DIRECTORY_STRESS") != "1" {
		t.Skip("deep directory qualification")
	}
	ctx := context.Background()
	n := maxDirectoryEntries + 1
	r, media := rssScaleArchive(t, n, 0)
	id := testPodcastID
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	foreign := filepath.Join(media, "Example", "foreign.txt")
	catMust(t, os.WriteFile(foreign, []byte("unowned"), 0600))
	if e = beginDeletion(ctx, r, id, m.Generation, n); e == nil {
		t.Fatal("unowned file admitted")
	}
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
	catMust(t, os.Remove(foreign))
	if e = beginDeletion(ctx, r, id, m.Generation, n-1); !errors.Is(e, errSettings) {
		t.Fatal("incorrect count admitted", e)
	}
	catMust(t, beginDeletion(ctx, r, id, m.Generation, n))
	catalogueCount(t, r.catalogue, "deletion_files", n)
	countRemoved := func(want int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var got int
			if e := q.QueryRowContext(ctx, "SELECT count(*) FROM deletion_files WHERE phase='removed'").Scan(&got); e != nil {
				return e
			}
			if got != want {
				t.Fatalf("removed %d, want %d", got, want)
			}
			return nil
		}))
	}
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if done {
		t.Fatal("unbounded deletion pass")
	}
	countRemoved(deletionPassFiles)
	catMust(t, os.WriteFile(foreign, []byte("unowned"), 0600))
	if done, e = processDeletion(ctx, r, id, nil); done || e == nil {
		t.Fatal("unknown file not held", e)
	}
	countRemoved(deletionPassFiles)
	catMust(t, os.Remove(foreign))
	done, e = processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if done {
		t.Fatal("unbounded recovery pass")
	}
	countRemoved(2 * deletionPassFiles)
	t.Logf("approved %d owned files, removed %d in bounded passes with unknown-file hold and recovery", n, 2*deletionPassFiles)
}

func TestDeletionRemainingPlanAndFullCompletion(t *testing.T) {
	ctx := context.Background()
	n := 3*deletionPassFiles + 1
	r, media := rssScaleArchive(t, n, 0)
	id := testPodcastID
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, beginDeletion(ctx, r, id, m.Generation, n))
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if done {
		t.Fatal("unbounded pass")
	}
	p, e := loadDeletionPlanView(ctx, r.catalogue, id, true)
	catMust(t, e)
	var count int
	catMust(t, p.index.QueryRowContext(ctx, "SELECT count(*) FROM planned").Scan(&count))
	p.close()
	if count != n-deletionPassFiles {
		t.Fatal("remaining plan size", count)
	}
	var removed string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT exact_name FROM deletion_files WHERE podcast_id=? AND phase='removed' LIMIT 1", id).Scan(&removed)
	}))
	foreign := filepath.Join(media, "Example", removed)
	catMust(t, os.WriteFile(foreign, []byte("unowned replacement"), 0600))
	if done, e = processDeletion(ctx, r, id, nil); done || e == nil {
		t.Fatal("replacement not held", e)
	}
	b, e := os.ReadFile(foreign)
	catMust(t, e)
	if string(b) != "unowned replacement" {
		t.Fatal("replacement modified")
	}
	catMust(t, os.Remove(foreign))
	for i := 0; i < 3; i++ {
		done, e = processDeletion(ctx, r, id, nil)
		catMust(t, e)
		if done != (i == 2) {
			t.Fatal("unexpected completion", i, done)
		}
	}
	catalogueCount(t, r.catalogue, "deletion_files", 0)
	catalogueCount(t, r.catalogue, "podcasts", 0)
}

// A namespace change after preparation or a change to a later prepared inode
// must not be hidden by batched journal authorization.
func TestDeletionBatchRechecksPreparedEvidence(t *testing.T) {
	for _, kind := range []string{"foreign-name", "changed-bytes"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			r, _, media, id, gen := deletionFixture(t)
			catMust(t, beginDeletion(ctx, r, id, gen, 2))
			p, e := loadDeletionPlan(ctx, r.catalogue, id)
			catMust(t, e)
			var names []string
			catMust(t, p.each(ctx, true, func(f deletionFile) error {
				names = append(names, f.name)
				return nil
			}))
			p.close()
			if len(names) != 3 {
				t.Fatal("unexpected fixture", len(names))
			}
			target := filepath.Join(media, p.folder, names[1])
			original, e := os.ReadFile(target)
			catMust(t, e)
			foreign := filepath.Join(media, p.folder, "unexpected.txt")
			changed := append([]byte(nil), original...)
			changed[0] ^= 1
			called := false
			done, e := processDeletion(ctx, r, id, func(step string) error {
				if step != "deletion-unlinking" || called {
					return nil
				}
				called = true
				if kind == "foreign-name" {
					return os.WriteFile(foreign, []byte("unowned"), 0600)
				}
				return os.WriteFile(target, changed, 0640)
			})
			if !called || done || e == nil {
				t.Fatal("changed evidence admitted", done, e)
			}
			if kind == "foreign-name" {
				for _, name := range names {
					_, e := os.Stat(filepath.Join(media, p.folder, name))
					catMust(t, e)
				}
				b, e := os.ReadFile(foreign)
				catMust(t, e)
				if string(b) != "unowned" {
					t.Fatal("foreign bytes modified")
				}
				catMust(t, os.Remove(foreign))
			} else {
				b, e := os.ReadFile(target)
				catMust(t, e)
				if string(b) != string(changed) {
					t.Fatal("changed bytes removed or overwritten")
				}
				if done, e = processDeletion(ctx, r, id, nil); done || e == nil {
					t.Fatal("changed bytes accepted on resume")
				}
				catMust(t, os.WriteFile(target, original, 0640))
			}
			done, e = processDeletion(ctx, r, id, nil)
			catMust(t, e)
			if !done {
				t.Fatal("restored evidence did not permit completion")
			}
			catalogueCount(t, r.catalogue, "deletion_files", 0)
		})
	}
}

// A scoped background worker must survive a busy foreground turn, but must
// not begin a catalogue operation once its service context is cancelled.
func TestDeletionWorkerCatalogueWaitAndCancellation(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), catalogueQueuedContext{}, true))
		c.mu.Lock()
		started := make(chan struct{})
		finished := make(chan error, 1)
		var visited atomic.Bool
		go func() {
			close(started)
			finished <- c.read(ctx, func(q *sql.Conn) error {
				visited.Store(true)
				var n int
				return q.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&n)
			})
		}()
		<-started
		// The same busy mutex does not expand management admission.
		if e := c.read(context.Background(), func(*sql.Conn) error { return nil }); !errors.Is(e, errWriterBusy) {
			c.mu.Unlock()
			cancel()
			<-finished
			t.Fatal("foreground read did not refuse busy catalogue", e)
		}
		select {
		case e := <-finished:
			c.mu.Unlock()
			cancel()
			t.Fatal("background worker abandoned admission", e)
		case <-time.After(300 * time.Millisecond):
		}
		if cancelled {
			cancel()
		}
		c.mu.Unlock()
		e := <-finished
		cancel()
		if cancelled {
			if e == nil || visited.Load() {
				t.Fatal("cancelled worker entered catalogue", e)
			}
		} else if e != nil || !visited.Load() {
			t.Fatal("waiting worker failed to progress", e)
		}
	}
}
