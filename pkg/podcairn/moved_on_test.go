package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// growingArchive is an archive whose feed can get more episodes.
type growingArchive struct {
	r        *archiveRoots
	cfg      Config
	id       string
	client   *checkedClient
	episodes *atomic.Int32
}

func newGrowingArchive(t *testing.T, episodes int32) *growingArchive {
	t.Helper()
	r, config, media := syntheticArchive(t)
	a := &growingArchive{r: r, cfg: remapConfig(config, media, "shared"), episodes: new(atomic.Int32)}
	a.episodes.Store(episodes)
	a.client = nativeTestClient(t, t.Context(), a.episodes, new(atomic.Bool))
	var e error
	a.id, e = createCatalogueSubscription(t.Context(), r, a.client, "https://media.invalid/feed")
	catMust(t, e)
	return a
}

func (a *growingArchive) fetch(t *testing.T) (n int) {
	t.Helper()
	for ; ; n++ {
		j, e := nextCatalogueJob(t.Context(), a.r.catalogue, a.id)
		if errors.Is(e, sql.ErrNoRows) {
			return n
		}
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(t.Context(), a.r, a.client, j))
	}
}

func (a *growingArchive) grow(t *testing.T, episodes int32) {
	t.Helper()
	a.episodes.Store(episodes)
	catMust(t, refreshCatalogue(t.Context(), a.r, a.client, a.id, nil))
}

func (a *growingArchive) remove(t *testing.T) error {
	t.Helper()
	ctx := t.Context()
	m, e := loadCatalogueMeta(ctx, a.r.catalogue, a.id)
	catMust(t, e)
	var owned, extras int
	catMust(t, a.r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE podcast_id=?1 AND phase='archived'),(SELECT count(*) FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?1)`, a.id).Scan(&owned, &extras)
	}))
	if e = beginConfirmedDeletion(ctx, a.r, a.id, m.Generation, owned, true, extras); e != nil {
		return e
	}
	for range 20 {
		if done, e := processDeletion(ctx, a.r, a.id, nil); done || e != nil {
			return e
		}
	}
	return errors.New("no end")
}

func mediaFiles(t *testing.T, media string) map[string]string {
	t.Helper()
	files := map[string]string{}
	catMust(t, filepath.WalkDir(media, func(path string, d os.DirEntry, e error) error {
		if e != nil || !d.Type().IsRegular() {
			return e
		}
		b, e := os.ReadFile(path)
		files[path] = catalogueDigest(b)
		return e
	}))
	return files
}

// A database backup can be restored whatever the archive did after it, and
// whatever was under way when it was made. No media file is lost or changed.
func TestRestoreAfterTheArchiveMovedOn(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		accept                     bool // needs --accept-missing
		archived, fetched, missing int  // after the restore, and after going on
	}{
		{"new-episode", false, 2, 1, 0},
		{"new-cover", false, 2, 0, 0},
		{"missing-file", true, 2, 0, 1},
		{"changed-file", true, 2, 0, 1},
		{"podcast-deleted", true, 2, 0, 2},
		{"during-deletion", false, 0, 0, 0},
		{"second-name", false, 2, 0, 0},
		{"during-download", false, 3, 0, 0},
		{"nothing-archived", false, 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := newGrowingArchive(t, 2)
			if tc.name != "nothing-archived" {
				a.fetch(t)
			}
			backup := snapshotRecoveryCopy(t, a.r)
			var one string
			for path := range mediaFiles(t, a.cfg.MediaDir) {
				if filepath.Ext(path) == ".mp3" {
					one = path
				}
			}
			second := filepath.Join(a.cfg.MediaDir, archivePrivate, archiveStaging, strings.Repeat("1", 32)+".mp3")
			switch tc.name {
			case "new-episode":
				a.grow(t, 3)
				a.fetch(t)
			case "new-cover":
				_, e := acquireCatalogueCover(ctx, a.r, a.client, a.id, newPassBudget())
				catMust(t, e)
			case "missing-file":
				catMust(t, os.Remove(one))
			case "changed-file":
				b, e := os.ReadFile(one)
				catMust(t, e)
				b[len(b)-1] ^= 1
				catMust(t, os.WriteFile(one, b, 0640))
			case "podcast-deleted":
				catMust(t, a.remove(t))
			case "during-deletion":
				m, e := loadCatalogueMeta(ctx, a.r.catalogue, a.id)
				catMust(t, e)
				catMust(t, beginConfirmedDeletion(ctx, a.r, a.id, m.Generation, 2, true, 0))
				backup = snapshotRecoveryCopy(t, a.r)
			case "nothing-archived":
				var folder string
				catMust(t, a.r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT folder_name FROM podcasts`).Scan(&folder)
				}))
				catMust(t, os.Remove(filepath.Join(a.cfg.MediaDir, folder)))
			case "second-name":
				catMust(t, os.Link(one, second))
			case "during-download":
				a.grow(t, 3)
				j, e := nextCatalogueJob(ctx, a.r.catalogue, a.id)
				catMust(t, e)
				catMust(t, ingestCatalogueEpisodeWithFault(ctx, a.r, a.client, j, func(step string) error {
					if step == "after-prepared-commit" {
						backup = snapshotRecoveryCopy(t, a.r)
					}
					return nil
				}))
			}
			snapshotRemoveSyntheticDB(t, a.r, a.cfg)
			before := mediaFiles(t, a.cfg.MediaDir)
			untouched := func() {
				t.Helper()
				now := mediaFiles(t, a.cfg.MediaDir)
				for path, hash := range before {
					if now[path] != hash && path != second {
						t.Fatal("a media file was lost or changed", filepath.Base(path))
					}
				}
			}
			e := restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil)
			if tc.accept {
				if !errors.Is(e, errSnapshotMediaMissing) {
					t.Fatal("an incomplete copy was not refused", e)
				}
				for _, name := range []string{catalogueName, restoreMarker} {
					if _, e := os.Lstat(filepath.Join(a.cfg.ConfigDir, name)); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("a refused restore left something behind", name, e)
					}
				}
				e = restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil, acceptMissingMedia)
			}
			catMust(t, e)
			untouched()
			a.r, e = acquireArchiveRoots(ctx, a.cfg.ConfigDir, a.cfg.MediaDir, false)
			catMust(t, e)
			defer a.r.Close()
			catMust(t, inventoryRootClaims(ctx, a.r))
			catMust(t, recoverAcquisitions(ctx, a.r))
			var archived, missing int
			catMust(t, a.r.catalogue.read(ctx, func(q *sql.Conn) error {
				if held, e := snapshotUnfinished(ctx, q); e != nil || held {
					t.Error("unfinished work was restored", e)
				}
				return q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(verification_status IN ('missing','mismatch')),0) FROM episodes WHERE phase='archived'`).Scan(&archived, &missing)
			}))
			if archived != tc.archived || missing != tc.missing {
				t.Fatal("wrong episodes after the restore", archived, missing)
			}
			if tc.name == "during-deletion" {
				catalogueCount(t, a.r.catalogue, "podcasts", 0)
				return
			}
			// The archive can go on, and nothing takes the name of a file.
			_, e = setCataloguePause(ctx, a.r, a.id, false, nil)
			catMust(t, e)
			catMust(t, refreshCatalogue(ctx, a.r, a.client, a.id, nil))
			if n := a.fetch(t); n != tc.fetched {
				t.Fatal("wrong number of downloads", n)
			}
			untouched()
		})
	}
}

func simulateFreeSpace(t *testing.T, change func(*diskReservePolicy)) {
	t.Helper()
	sharedDisk.Lock()
	old := sharedDisk.policy
	change(&sharedDisk.policy)
	sharedDisk.Unlock()
	t.Cleanup(func() {
		sharedDisk.Lock()
		sharedDisk.policy = old
		sharedDisk.Unlock()
	})
}

// Below the reserve there are no downloads, but the archive stays usable.
func TestArchiveStaysUsableBelowReserve(t *testing.T) {
	ctx := t.Context()
	a := newGrowingArchive(t, 2)
	a.fetch(t)
	a.grow(t, 3)
	simulateFreeSpace(t, func(p *diskReservePolicy) { p.absolute = 1 << 60 })
	if _, e := reserveSharedDisk(a.r.media, 1<<20); !errors.Is(e, errBudget) {
		t.Fatal("the reserve is not kept from downloads", e)
	}
	catMust(t, a.r.Close())
	var e error
	a.r, e = acquireArchiveRoots(ctx, a.cfg.ConfigDir, a.cfg.MediaDir, false)
	catMust(t, e)
	defer a.r.Close()
	catMust(t, inventoryRootClaims(ctx, a.r))
	catMust(t, recoverAcquisitions(ctx, a.r))
	_, e = setCataloguePause(ctx, a.r, a.id, true, nil)
	catMust(t, e)
	catMust(t, a.remove(t))
	// Even essential work leaves something free.
	simulateFreeSpace(t, func(p *diskReservePolicy) { p.rest = 1 << 60 })
	if _, e := reserveEssentialDisk(a.r.media, 1); !errors.Is(e, errBudget) {
		t.Fatal("the disk can be filled completely", e)
	}
}

// Space that runs short while a recording arrives doesn't keep it from being
// saved. It was admitted, and it is not fetched again.
func TestAdmittedDownloadIsSaved(t *testing.T) {
	ctx := t.Context()
	a := newGrowingArchive(t, 1)
	requests := 0
	base := a.client.http.Transport
	a.client.http.Transport = acquisitionTransport(func(q *http.Request) (*http.Response, error) {
		resp, e := base.RoundTrip(q)
		if e == nil && strings.HasPrefix(q.URL.Path, "/audio") {
			requests++
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(resp.Body, onRead(func() {
				sharedDisk.Lock()
				sharedDisk.policy.absolute = 1 << 60
				sharedDisk.Unlock()
			})), resp.Body}
		}
		return resp, e
	})
	s := newScheduler(ctx, &App{Roots: a.r, DataDir: a.cfg.MediaDir, Client: a.client, Heartbeat: NewPollHeartbeat()})
	for range 3 {
		s.mediaReady[a.id] = true
		simulateFreeSpace(t, func(p *diskReservePolicy) { *p = defaultDiskReserve() })
		s.acquireReady(newPassBudget())
	}
	if n, e := nativeTestArchived(ctx, a.r); e != nil || n != 1 || requests != 1 {
		t.Fatal("an admitted download was not saved", n, requests, e)
	}
}

type onRead func()

func (f onRead) Read([]byte) (int, error) { f(); return 0, io.EOF }

// Each save makes a running backup start again. It ends anyway, and pages and
// feeds can read all the time.
func TestBackupEndsDespiteFrequentSaves(t *testing.T) {
	ctx := context.WithValue(t.Context(), catalogueQueuedContext{}, true)
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	save := func(n int) error {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET title=? WHERE podcast_id=?`, fmt.Sprint(n), testPodcastID)
			return e
		})
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE podcasts SET next_ordinal=1000000 WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM n WHERE i<4000) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,phase,ordinal) SELECT printf('%032x',i+1000),?,1767225600000,'guid',printf('episode-%d',i),'Episode',printf('%.*c',2000,'x'),'pending',i FROM n`, testPodcastID)
		return e
	}))
	store, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer store.close()
	steps, waited := 0, 0
	var saved chan error
	_, e = store.publish(ctx, time.Now(), func(step string) error {
		if step != "snapshot-step" {
			return nil
		}
		steps++
		if steps > 2000 {
			return errors.New("the backup doesn't end")
		}
		if saved != nil {
			select {
			case e := <-saved:
				saved = nil
				return e
			default:
			}
			// Saves wait now, readers don't.
			waited++
			short, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			return r.catalogue.read(short, func(q *sql.Conn) error { return nil })
		}
		done := make(chan error, 1)
		n := steps
		go func() { done <- save(n) }()
		select {
		case e := <-done:
			return e
		case <-time.After(300 * time.Millisecond):
			saved = done
		}
		return nil
	})
	catMust(t, e)
	if waited == 0 {
		t.Fatal("no save was held back", steps)
	}
	if saved != nil {
		catMust(t, <-saved)
	}
}

// A reserved name without a file, and a file that is gone already, don't keep a
// podcast from being deleted. A file at such a name does.
func TestDeletionWithoutFiles(t *testing.T) {
	for _, name := range []string{"reserved", "gone", "reserved-occupied"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			a := newGrowingArchive(t, 2)
			if name == "gone" {
				a.fetch(t)
				for path := range mediaFiles(t, a.cfg.MediaDir) {
					if filepath.Ext(path) == ".mp3" {
						catMust(t, os.Remove(path))
						break
					}
				}
				catMust(t, a.remove(t))
				catalogueCount(t, a.r.catalogue, "podcasts", 0)
				return
			}
			j, e := nextCatalogueJob(ctx, a.r.catalogue, a.id)
			catMust(t, e)
			stop := errors.New("synthetic interruption")
			if e = ingestCatalogueEpisodeWithFault(ctx, a.r, a.client, j, func(step string) error {
				if step == "after-prepared-commit" {
					return stop
				}
				return nil
			}); e == nil {
				t.Fatal("not interrupted")
			}
			catMust(t, a.r.Close())
			a.r, e = acquireArchiveRoots(ctx, a.cfg.ConfigDir, a.cfg.MediaDir, false)
			catMust(t, e)
			defer a.r.Close()
			staging := filepath.Join(a.cfg.MediaDir, archivePrivate, archiveStaging)
			left, e := os.ReadDir(staging)
			catMust(t, e)
			for _, v := range left {
				catMust(t, os.Remove(filepath.Join(staging, v.Name())))
			}
			catMust(t, recoverAcquisitions(ctx, a.r))
			var folder, file string
			catMust(t, a.r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT p.folder_name,c.exact_name FROM path_claims c JOIN podcasts p USING(podcast_id) WHERE c.reason='owned'`).Scan(&folder, &file)
			}))
			path := filepath.Join(a.cfg.MediaDir, folder, file)
			if name == "reserved-occupied" {
				catMust(t, os.WriteFile(path, []byte("x"), 0640))
				if e = a.remove(t); e == nil {
					t.Fatal("deleted a podcast although a file has the reserved name")
				}
				if b, e := os.ReadFile(path); e != nil || !bytes.Equal(b, []byte("x")) {
					t.Fatal("the file was touched", e)
				}
				return
			}
			catMust(t, a.remove(t))
			catalogueCount(t, a.r.catalogue, "podcasts", 0)
		})
	}
}
