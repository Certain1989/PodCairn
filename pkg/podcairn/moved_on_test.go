package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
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
		{"during-download", false, 3, 0, 0},
		// A checked download that never got its name is archived, but missing.
		{"during-lost-download", false, 3, 0, 1},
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
			case "during-download", "during-lost-download":
				old := mediaFiles(t, a.cfg.MediaDir)
				a.grow(t, 3)
				j, e := nextCatalogueJob(ctx, a.r.catalogue, a.id)
				catMust(t, e)
				catMust(t, ingestCatalogueEpisodeWithFault(ctx, a.r, a.client, j, func(step string) error {
					if step == "after-prepared-commit" {
						backup = snapshotRecoveryCopy(t, a.r)
					}
					return nil
				}))
				for path := range mediaFiles(t, a.cfg.MediaDir) {
					if old[path] == "" && tc.name == "during-lost-download" {
						catMust(t, os.Remove(path))
					}
				}
			}
			snapshotRemoveSyntheticDB(t, a.r, a.cfg)
			before := mediaFiles(t, a.cfg.MediaDir)
			untouched := func() {
				t.Helper()
				now := mediaFiles(t, a.cfg.MediaDir)
				for path, hash := range before {
					if now[path] != hash {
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
					t.Error("wrong unfinished work after the restore", held, e)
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

// A second name of an archived file is refused, whatever it looks like, because
// nothing shows who made it. It can be taken away, and then the restore works.
func TestRestoreRefusesSecondName(t *testing.T) {
	staging := archivePrivate + "/" + archiveStaging + "/"
	// The last two come before and after every other path.
	for _, name := range []string{staging + strings.Repeat("1", 32) + ".mp3", staging + "cover-" + strings.Repeat("1", 32), "0-note", "zz-note"} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			a := newGrowingArchive(t, 1)
			a.fetch(t)
			backup := snapshotRecoveryCopy(t, a.r)
			var one string
			for path := range mediaFiles(t, a.cfg.MediaDir) {
				if filepath.Ext(path) == ".mp3" {
					one = path
				}
			}
			second := filepath.Join(a.cfg.MediaDir, name)
			catMust(t, os.Link(one, second))
			snapshotRemoveSyntheticDB(t, a.r, a.cfg)
			before, log := mediaFiles(t, a.cfg.MediaDir), captureFaultLog(t)
			for _, options := range [][]snapshotRestoreOption{nil, {acceptMissingMedia}} {
				if e := restoreCatalogueSnapshot(t.Context(), a.cfg, backup, false, nil, options...); !errors.Is(e, errSnapshotMediaMismatch) || errors.Is(e, errSnapshotMediaMissing) {
					t.Fatal(e)
				}
			}
			for _, name := range []string{catalogueName, restoreMarker} {
				if _, e := os.Lstat(filepath.Join(a.cfg.ConfigDir, name)); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("a refused restore left something behind", name, e)
				}
			}
			if !maps.Equal(before, mediaFiles(t, a.cfg.MediaDir)) {
				t.Fatal("a name was taken away")
			}
			if !strings.Contains(log.String(), filepath.Base(one)) || !strings.Contains(log.String(), "second_name="+name) {
				t.Fatal("the names are not in the log", log.String())
			}
			catMust(t, os.Remove(second))
			catMust(t, restoreCatalogueSnapshot(t.Context(), a.cfg, backup, false, nil))
		})
	}
}

// A file in the podcast's folder is never taken for a private original of the
// backup, whatever it holds: nothing shows who put it there. If PodCairn did,
// it can be moved back by hand.
func TestRestoreKeepsPrivateOriginal(t *testing.T) {
	for _, tc := range []struct {
		name             string
		private, public  bool
		changed          bool
		protected, newer int
		accept           bool
	}{
		{"moved", false, true, false, 1, 1, true},
		{"moved-back", false, true, false, 1, 0, true},
		{"both", true, true, false, 1, 1, false},
		{"both-changed", true, true, true, 1, 1, true},
		{"unmoved", true, false, false, 1, 0, false},
		{"gone", false, false, false, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := newGrowingArchive(t, 1)
			a.fetch(t)
			var public, name string
			catMust(t, a.r.catalogue.write(ctx, func(tx *sql.Tx) error {
				var folder string
				if e := tx.QueryRow(`SELECT p.folder_name,n.exact_name FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id AND n.reason='owned'`).Scan(&folder, &name); e != nil {
					return e
				}
				public = filepath.Join(a.cfg.MediaDir, folder, name)
				_, e := tx.Exec(`INSERT INTO protected_originals SELECT episode_id,'unqualified-media-metadata' FROM episodes`)
				return e
			}))
			dir, e := protectedDirectory(ctx, a.r, a.id, true)
			catMust(t, e)
			dir.Close()
			private := filepath.Join(a.cfg.MediaDir, archivePrivate, protectedFolder(a.id), name)
			b, e := os.ReadFile(public)
			catMust(t, e)
			catMust(t, os.Remove(public))
			catMust(t, os.WriteFile(private, b, 0600))
			backup := snapshotRecoveryCopy(t, a.r)
			if tc.public {
				catMust(t, os.WriteFile(public, b, 0640))
				catMust(t, os.Chmod(public, 0640))
			}
			if tc.changed {
				b[len(b)-1] ^= 1
				catMust(t, os.WriteFile(private, b, 0600))
			}
			if !tc.private {
				catMust(t, os.Remove(private))
			}
			before := mediaFiles(t, a.cfg.MediaDir)
			snapshotRemoveSyntheticDB(t, a.r, a.cfg)
			log := captureFaultLog(t)
			e = restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil)
			if tc.accept {
				if !errors.Is(e, errSnapshotMediaMissing) || !strings.Contains(log.String(), protectedFolder(a.id)+"/"+name) {
					t.Fatal(e, log.String())
				}
				if tc.name == "moved-back" { // as the guide says
					catMust(t, os.Rename(public, private))
					catMust(t, os.Chmod(private, 0600))
					before = mediaFiles(t, a.cfg.MediaDir)
					e = restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil)
				} else {
					e = restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil, acceptMissingMedia)
				}
			}
			catMust(t, e)
			if after := mediaFiles(t, a.cfg.MediaDir); !maps.Equal(before, after) {
				t.Fatal("a media file was changed")
			}
			a.r, e = acquireArchiveRoots(ctx, a.cfg.ConfigDir, a.cfg.MediaDir, false)
			catMust(t, e)
			defer a.r.Close()
			catalogueCount(t, a.r.catalogue, "protected_originals", tc.protected)
			var status string
			catMust(t, a.r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT verification_status FROM episodes`).Scan(&status)
			}))
			if want := map[string]string{"both-changed": "mismatch", "gone": "missing", "moved": "missing"}[tc.name]; want == "" && status != "verified" || want != "" && status != want {
				t.Fatal("wrong state", status)
			}
		})
	}
}

// Extras that have other bytes are marked as changed, with the digest that
// they have now, and missing ones as missing.
func TestRestoreMarksExtras(t *testing.T) {
	ctx := t.Context()
	config, media, _ := unpackReleasedArchive(t, "v2.0.0-beta.7")
	cfg := remapConfig(config, media, "shared")
	r, _, e := openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	paths, want := map[string]string{}, map[string]string{}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id ORDER BY a.asset_id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var podcast, asset string
			if e = rows.Scan(&podcast, &asset); e != nil {
				return e
			}
			paths[asset] = filepath.Join(cfg.MediaDir, archivePrivate, protectedFolder(podcast), companionFilename(asset))
		}
		return rows.Err()
	}))
	if len(paths) < 3 {
		t.Fatal("too few extras", len(paths))
	}
	backup := snapshotRecoveryCopy(t, r)
	for asset, path := range paths {
		switch len(want) {
		case 0:
			b, e := os.ReadFile(path)
			catMust(t, e)
			b = append(b, 'x')
			catMust(t, os.WriteFile(path, b, 0600))
			want[asset] = "mismatch " + catalogueDigest(b)
		case 1:
			catMust(t, os.Remove(path))
			want[asset] = "missing "
		}
	}
	snapshotRemoveSyntheticDB(t, r, cfg)
	catMust(t, restoreCatalogueSnapshot(ctx, cfg, backup, false, nil, acceptMissingMedia))
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		for asset := range paths {
			var got string
			e := q.QueryRowContext(ctx, `SELECT status||' '||coalesce(observed_sha256,'') FROM companion_file_observations WHERE asset_id=?`, asset).Scan(&got)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if w := want[asset]; w != "" && got != w || w == "" && (strings.HasPrefix(got, "missing") || strings.HasPrefix(got, "mismatch")) {
				t.Error(got, "instead of", w)
			}
		}
		return nil
	}))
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

// A private original that a restored catalogue doesn't know keeps its file, and
// the episode is downloaded again under another name.
func TestUnknownPrivateOriginalKeepsItsName(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	at := mp3FrameLength(raw[:4])
	damaged := bytes.Join([][]byte{bytes.Repeat(raw, 3), []byte("foreign"), raw[at:]}, nil)
	dir, e := protectedDirectory(ctx, r, testPodcastID, true)
	catMust(t, e)
	dir.Close()
	private := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID))
	unknown := filepath.Join(private, "2026-01-05-episode-0.mp3")
	catMust(t, os.WriteFile(unknown, []byte("written after the backup"), 0600))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(damaged), j))
	requirePrivateOriginal(t, r, j.id)
	assertUpgradeBytes(t, unknown, []byte("written after the backup"))
	assertUpgradeBytes(t, filepath.Join(private, "2026-01-05-episode-0-2.mp3"), damaged)
}
