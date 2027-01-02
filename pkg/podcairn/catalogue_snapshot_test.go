package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCatalogueSnapshotConcurrentWriter(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// The actual source spans many steps; commit a correlated pair of values
	// after the first page batch, while the independent backup connection lives.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=2001,title='before' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM seq WHERE i<2000) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,ordinal) SELECT printf('%032x',i+1000),?,1767225600000,'guid',printf('episode-%d',i),'Episode','pending',i FROM seq`, testPodcastID)
		return e
	}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET title='before' WHERE episode_id=?`, testEpisodeID)
		return e
	}))
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	steps := 0
	var writerElapsed time.Duration
	start := time.Now()
	m, e := s.publish(ctx, start, func(point string) error {
		if point != "snapshot-step" {
			return nil
		}
		steps++
		if steps != 1 {
			return nil
		}
		now := time.Now()
		writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		e := r.catalogue.write(writeCtx, func(tx *sql.Tx) error {
			if _, e := tx.Exec(`UPDATE podcasts SET title='after' WHERE podcast_id=?`, testPodcastID); e != nil {
				return e
			}
			_, e := tx.Exec(`UPDATE episodes SET title='after' WHERE episode_id=?`, testEpisodeID)
			return e
		})
		writerElapsed = time.Since(now)
		return e
	})
	catMust(t, e)
	if steps < 2 {
		t.Fatal("fixture did not exercise incremental copying")
	}
	got, e := s.read(ctx, m.name())
	catMust(t, e)
	if got != m {
		t.Fatal("publication evidence differs")
	}
	d, e := openChildDir(s.dir, m.name())
	catMust(t, e)
	defer d.Close()
	c, e := openCatalogueMode(ctx, d, r.id, false, true)
	catMust(t, e)
	defer c.Close()
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		var p, v string
		var count int
		if e := q.QueryRowContext(ctx, `SELECT p.title,e.title,(SELECT count(*) FROM episodes) FROM podcasts p JOIN episodes e ON p.podcast_id=e.podcast_id WHERE e.episode_id=?`, testEpisodeID).Scan(&p, &v, &count); e != nil {
			return e
		}
		if p != "after" || p != v || count != 2000 {
			t.Fatal("torn or stale snapshot after committed write", p, v, count)
		}
		return nil
	}))
	t.Logf("snapshot bytes=%d steps=%d elapsed=%s concurrent transaction=%s", m.Size, steps, time.Since(start), writerElapsed)
}

func TestCatalogueSnapshotPublicationRefusals(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	if s, e := openSnapshotStore(r, root, true); e == nil {
		s.close()
		t.Fatal("ordinary directory admitted as production mount")
	}
	if s, e := openSnapshotStore(r, media, false); e == nil {
		s.close()
		t.Fatal("media alias admitted")
	}
	foreign := privateTestDir(t, filepath.Join(t.TempDir(), "foreign"))
	d := privateTestDir(t, filepath.Join(foreign, catalogueSnapshotDir))
	catMust(t, os.WriteFile(filepath.Join(d, "foreign"), []byte("foreign"), 0600))
	if s, e := openSnapshotStore(r, foreign, false); e == nil {
		s.close()
		t.Fatal("foreign namespace adopted")
	}
	assertUpgradeBytes(t, filepath.Join(d, "foreign"), []byte("foreign"))
	catMust(t, os.Chmod(root, 0750))
	if s, e := openSnapshotStore(r, root, false); e == nil {
		s.close()
		t.Fatal("shared backup root accepted")
	}
	catMust(t, os.Chmod(root, 0700))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	m, e := s.publish(ctx, time.Now(), nil)
	catMust(t, e)
	before := mustReadForward(t, filepath.Join(root, catalogueSnapshotDir, m.name(), catalogueName))
	fail := errors.New("synthetic interruption")
	for _, point := range []string{"snapshot-stage", "snapshot-step", "snapshot-copied", "snapshot-verified", "snapshot-renamed", "snapshot-durable"} {
		t.Run(point, func(t *testing.T) {
			hit := false
			v, e := s.publish(ctx, time.Now(), func(step string) error {
				if step == point {
					assertVisibleOwnedTree(t, root)
					hit = true
					return fail
				}
				return nil
			})
			if !hit || !errors.Is(e, fail) || v != (snapshotManifest{}) {
				t.Fatal("interrupted operation counted as success", e)
			}
			check, e := s.read(ctx, m.name())
			catMust(t, e)
			if check != m {
				t.Fatal("previous copy changed")
			}
			assertUpgradeBytes(t, filepath.Join(root, catalogueSnapshotDir, m.name(), catalogueName), before)
		})
	}
	// A substituted pathname must not authorize publication on the old mount.
	moved := root + "-detached"
	catMust(t, os.Rename(root, moved))
	catMust(t, os.Mkdir(root, 0700))
	if _, e = s.publish(ctx, time.Now(), nil); e == nil {
		t.Fatal("replaced backup root accepted")
	}
	assertEmptyDirectorySnapshot(t, root)
	assertUpgradeBytes(t, filepath.Join(moved, catalogueSnapshotDir, m.name(), catalogueName), before)
}

func assertEmptyDirectorySnapshot(t *testing.T, path string) {
	t.Helper()
	entries, e := os.ReadDir(path)
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("unexpected writes in destination")
	}
}

func TestCatalogueSnapshotEvidence(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	for _, kind := range []string{"extra", "tampered-db", "manifest", "foreign-task", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			m, e := s.publish(ctx, time.Now(), nil)
			catMust(t, e)
			path := filepath.Join(root, catalogueSnapshotDir, m.name())
			switch kind {
			case "extra":
				catMust(t, os.WriteFile(filepath.Join(path, "foreign"), []byte("foreign"), 0600))
			case "tampered-db":
				f, e := os.OpenFile(filepath.Join(path, catalogueName), os.O_WRONLY, 0)
				catMust(t, e)
				_, e = f.WriteAt([]byte("invalid"), 0)
				catMust(t, e)
				catMust(t, f.Close())
			case "manifest":
				catMust(t, os.WriteFile(filepath.Join(path, catalogueSnapshotManifest), []byte("{}"), 0600))
			case "foreign-task":
				d, e := openAbsoluteDir(path)
				catMust(t, e)
				defer d.Close()
				catMust(t, os.Remove(filepath.Join(path, catalogueSnapshotManifest)))
				m.TaskID = fmt.Sprintf("%032x", 1)
				catMust(t, writeSnapshotJSON(d, catalogueSnapshotManifest, m))
			case "symlink":
				catMust(t, os.Remove(filepath.Join(path, catalogueName)))
				catMust(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(path, catalogueName)))
			case "hardlink":
				catMust(t, os.Link(filepath.Join(path, catalogueName), filepath.Join(root, "alias-"+m.SnapshotID)))
			}
			if _, e = s.read(ctx, m.name()); e == nil {
				t.Fatal("unverified snapshot accepted")
			}
		})
	}
	// The source is independent of every failure or changed backup occupant.
	var stream bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &stream))
	if stream.Len() == 0 {
		t.Fatal("source unavailable")
	}
}

func TestCatalogueSnapshotRetention(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	if other, e := openSnapshotStore(r, root, false); e == nil {
		other.close()
		t.Fatal("concurrent task admitted")
	}
	now := time.Now()
	var copies []snapshotManifest
	for i := 0; i < 4; i++ {
		m, e := s.publish(ctx, now.Add(time.Duration(i)*time.Minute), nil)
		catMust(t, e)
		copies = append(copies, m)
	}
	catMust(t, s.prune(ctx, copies[3], 0, nil))
	for _, m := range copies {
		_, e := s.read(ctx, m.name())
		catMust(t, e)
	}
	// A valid but older wall clock publication must be retained, and foreign
	// data must remain untouched, even if it uses our naming convention.
	foreign := filepath.Join(root, catalogueSnapshotDir, "snapshot-00000000000000000000000000000001")
	catMust(t, os.Mkdir(foreign, 0700))
	catMust(t, os.WriteFile(filepath.Join(foreign, "foreign"), []byte("foreign"), 0600))
	bundle := filepath.Join(root, catalogueSnapshotDir, "full-backup")
	catMust(t, os.Mkdir(bundle, 0700))
	catMust(t, os.WriteFile(filepath.Join(bundle, "foreign"), []byte("bundle"), 0600))
	latest, e := s.publish(ctx, now.Add(-time.Hour), nil)
	catMust(t, e)
	if e = s.prune(ctx, latest, 2, nil); !errors.Is(e, errSnapshotPrune) {
		t.Fatal("unknown entry not reported", e)
	}
	for _, m := range []snapshotManifest{latest, copies[3]} {
		_, e = s.read(ctx, m.name())
		catMust(t, e)
	}
	for _, m := range copies[:3] {
		if pathExistsAt(s.dir, m.name()) {
			t.Fatal("old verified copy retained")
		}
	}
	assertUpgradeBytes(t, filepath.Join(foreign, "foreign"), []byte("foreign"))
	assertUpgradeBytes(t, filepath.Join(bundle, "foreign"), []byte("bundle"))
}

// Copies of a version whose database this program no longer reads rotate like
// all others, as long as their bytes are those that version recorded.
func TestCatalogueSnapshotRetentionOldSchemas(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	now := time.Now()
	publish := func(minute int) snapshotManifest {
		t.Helper()
		m, e := s.publish(ctx, now.Add(time.Duration(minute)*time.Minute), nil)
		catMust(t, e)
		return m
	}
	path := func(m snapshotManifest, name string) string {
		return filepath.Join(root, catalogueSnapshotDir, m.name(), name)
	}
	record := func(m snapshotManifest) {
		t.Helper()
		d, e := openAbsoluteDir(path(m, ""))
		catMust(t, e)
		defer d.Close()
		catMust(t, os.Remove(path(m, catalogueSnapshotManifest)))
		catMust(t, writeSnapshotJSON(d, catalogueSnapshotManifest, m))
	}
	old := func(minute, version int) snapshotManifest {
		t.Helper()
		m := publish(minute)
		data, e := os.ReadFile(path(m, catalogueName))
		catMust(t, e)
		binary.BigEndian.PutUint32(data[60:], uint32(version))
		catMust(t, os.WriteFile(path(m, catalogueName), data, 0600))
		m.SchemaVersion, m.SHA256 = version, catalogueDigest(data)
		record(m)
		return m
	}
	present := func(want bool, copies ...snapshotManifest) {
		t.Helper()
		for _, m := range copies {
			if pathExistsAt(s.dir, m.name()) != want {
				t.Fatalf("schema %d: present is not %v", m.SchemaVersion, want)
			}
		}
	}
	first, second := old(0, catalogueVersion-4), old(1, catalogueVersion-2)
	third, latest := publish(2), publish(3)
	// With room to spare they count and stay, and nothing is reported.
	catMust(t, s.prune(ctx, latest, 4, nil))
	present(true, first, second, third, latest)
	// Restoring still refuses them.
	d, e := openAbsoluteDir(path(second, ""))
	catMust(t, e)
	defer d.Close()
	if _, e = readCatalogueSnapshot(ctx, d, s.owner.ArchiveID, r.permissions); e == nil {
		t.Fatal("copy of an unsupported schema admitted for restoring")
	}
	// The oldest ones go first.
	catMust(t, s.prune(ctx, latest, 3, nil))
	present(false, first)
	present(true, second, third, latest)
	catMust(t, s.prune(ctx, latest, 1, nil))
	present(false, second, third)
	present(true, latest)

	change := func(m snapshotManifest, name string) {
		t.Helper()
		data, e := os.ReadFile(path(m, name))
		catMust(t, e)
		data[len(data)-1] ^= 1
		catMust(t, os.WriteFile(path(m, name), data, 0600))
	}
	for _, kind := range []string{"database", "settings", "size", "version", "newer", "task", "extra", "readable"} {
		t.Run(kind, func(t *testing.T) {
			m := old(-10, catalogueVersion-2)
			switch kind {
			case "database":
				change(m, catalogueName)
			case "settings":
				change(m, settingsName)
			case "size":
				m.Size++
				record(m)
			case "version":
				m.SchemaVersion--
				record(m)
			case "newer":
				catMust(t, os.RemoveAll(path(m, "")))
				m = old(-10, catalogueVersion+1)
			case "task":
				m.TaskID = fmt.Sprintf("%032x", 1)
				record(m)
			case "extra":
				catMust(t, os.WriteFile(path(m, "foreign"), []byte("foreign"), 0600))
			case "readable":
				// A copy that names a readable schema must also open.
				catMust(t, os.RemoveAll(path(m, "")))
				m = old(-10, catalogueVersion-1)
			}
			if e := s.prune(ctx, latest, 1, nil); !errors.Is(e, errSnapshotPrune) {
				t.Fatal("changed copy not reported", e)
			}
			present(true, m, latest)
			catMust(t, os.RemoveAll(path(m, "")))
		})
	}
	catMust(t, s.prune(ctx, latest, 1, nil))
}

func TestCatalogueSnapshotPruneFaults(t *testing.T) {
	for _, point := range []string{"snapshot-prune-renamed", "snapshot-prune-database", "snapshot-prune-settings", "snapshot-prune-manifest"} {
		t.Run(point, func(t *testing.T) {
			ctx := t.Context()
			r, _, _ := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			s, e := openSnapshotStore(r, root, false)
			catMust(t, e)
			defer s.close()
			now := time.Now()
			old, e := s.publish(ctx, now, nil)
			catMust(t, e)
			latest, e := s.publish(ctx, now.Add(time.Minute), nil)
			catMust(t, e)
			fail := errors.New("synthetic prune failure")
			if e = s.prune(ctx, latest, 1, func(step string) error {
				if step == point {
					return fail
				}
				return nil
			}); !errors.Is(e, fail) {
				t.Fatal("prune failure not reported", e)
			}
			got, e := s.read(ctx, latest.name())
			catMust(t, e)
			if got != latest {
				t.Fatal("new copy changed")
			}
			assertVisibleOwnedTree(t, root)
			held := "pruning-" + old.SnapshotID
			if !pathExistsAt(s.dir, held) {
				t.Fatal("interrupted deletion not held")
			}
			next, e := s.publish(ctx, now.Add(2*time.Minute), nil)
			catMust(t, e)
			if e = s.prune(ctx, next, 1, nil); !errors.Is(e, errSnapshotPrune) {
				t.Fatal("held deletion not reported", e)
			}
			if !pathExistsAt(s.dir, held) || pathExistsAt(s.dir, latest.name()) {
				t.Fatal("unsafe retry or verified rotation omitted")
			}
			got, e = s.read(ctx, next.name())
			catMust(t, e)
			if got != next {
				t.Fatal("next copy changed")
			}
		})
	}
}

func TestCatalogueSnapshotReserveFailure(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	m, e := s.publish(ctx, time.Now(), nil)
	catMust(t, e)
	t.Setenv("DISK_RESERVE_BYTES", "9223372036854775807")
	t.Setenv("DISK_RESERVE_PERCENT", "0")
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	cfg := LoadConfig()
	_, effective, e := resolveLocalPreferences(nil, cfg.preferenceOverrides)
	catMust(t, e)
	catMust(t, sharedDisk.setDeploymentPolicy(effective.reserve))
	if next, e := s.publish(ctx, time.Now(), nil); !errors.Is(e, errBudget) || next != (snapshotManifest{}) {
		t.Fatal("space reserve ignored", e)
	}
	got, e := s.read(ctx, m.name())
	catMust(t, e)
	if got != m {
		t.Fatal("last good copy changed")
	}
	n := 0
	catMust(t, s.scan(ctx, func(name string) error {
		if snapshotCandidateName(name) || strings.HasPrefix(name, "pending-") {
			n++
		}
		return nil
	}))
	if n != 1 {
		t.Fatal("unexpected stage or removal", n)
	}
}

// Only an attempt that was killed leaves its unfinished copy.
func TestCatalogueSnapshotRemovesUnfinishedCopy(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	left := func(prefix string) int {
		t.Helper()
		v, e := filepath.Glob(filepath.Join(anchorDir(s.dir), prefix+"-"+strings.Repeat("?", 32)))
		catMust(t, e)
		return len(v)
	}
	for _, step := range []string{"snapshot-stage", "snapshot-copied", "snapshot-verified"} {
		ctx, cancel := context.WithCancel(t.Context())
		_, e := s.publish(ctx, time.Now(), func(at string) error {
			if at == step {
				cancel()
			}
			return nil
		})
		cancel()
		if e == nil || left("pending") != 0 || left("snapshot") != 0 {
			t.Fatal(step, e, left("pending"), left("snapshot"))
		}
	}
	// Something unknown in it is never removed.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var foreign string
	if _, e = s.publish(ctx, time.Now(), func(at string) error {
		if at == "snapshot-copied" {
			v, _ := filepath.Glob(filepath.Join(anchorDir(s.dir), "pending-*"))
			foreign = filepath.Join(v[0], "foreign")
			cancel()
			return os.WriteFile(foreign, []byte("x"), 0600)
		}
		return nil
	}); e == nil {
		t.Fatal("a cancelled backup was published")
	}
	if b, e := os.ReadFile(foreign); e != nil || string(b) != "x" {
		t.Fatal("an unknown file was removed", e)
	}
	if _, e = s.publish(t.Context(), time.Now(), func(at string) error {
		if at == "snapshot-verified" {
			return errors.New("killed")
		}
		return nil
	}); e == nil || left("pending") != 2 {
		t.Fatal("the copy of a killed attempt was touched", e)
	}
	_, e = s.publish(t.Context(), time.Now(), nil)
	catMust(t, e)
	if left("snapshot") != 1 {
		t.Fatal("no backup afterwards")
	}
}

// Whatever the reason, the log says that an unfinished copy stays, and only then.
func TestCatalogueSnapshotSaysWhatStays(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	for _, c := range []struct {
		name  string
		does  func(string) error
		stays bool
	}{
		{"nothing", func(string) error { return nil }, false},
		{"unknown file", func(p string) error { return os.WriteFile(filepath.Join(p, "foreign"), []byte("x"), 0600) }, true},
		{"replaced", func(p string) error { return errors.Join(os.Rename(p, p+"-moved"), os.Mkdir(p, 0700)) }, true},
		{"closed", func(p string) error { return os.Chmod(p, 0) }, true},
		{"gone", func(p string) error { return os.Rename(p, p+"-moved") }, false},
	} {
		log := captureFaultLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		_, e := s.publish(ctx, time.Now(), func(at string) error {
			if at != "snapshot-copied" {
				return nil
			}
			defer cancel()
			v, _ := filepath.Glob(filepath.Join(anchorDir(s.dir), "pending-"+strings.Repeat("?", 32)))
			for _, p := range v {
				if m, e := filepath.Glob(filepath.Join(p, "*")); e == nil && len(m) > 0 && !strings.Contains(strings.Join(m, ""), "foreign") {
					return c.does(p)
				}
			}
			t.Fatal("no stage")
			return nil
		})
		cancel()
		if said := strings.Contains(log.String(), "the unfinished backup copy was not removed"); e == nil || said != c.stays || said && !strings.Contains(log.String(), "folder=pending-") {
			t.Error(c.name, e, log.String())
		}
		v, _ := filepath.Glob(filepath.Join(anchorDir(s.dir), "pending-*"))
		for _, p := range v {
			catMust(t, errors.Join(os.Chmod(p, 0700), os.RemoveAll(p)))
		}
	}
}

// Only what an attempt has made itself is removed with it, whatever its name.
func TestCatalogueSnapshotKeepsForeignFiles(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	own := t.TempDir()
	for _, step := range []string{"snapshot-stage", "snapshot-copied", "snapshot-verified"} {
		for _, name := range []string{catalogueName, catalogueName + "-journal", settingsName, catalogueSnapshotManifest} {
			t.Run(step+"/"+name, func(t *testing.T) {
				log := captureFaultLog(t)
				var stage, foreign string
				var before []string
				_, e := s.publish(t.Context(), time.Now(), func(at string) error {
					if at != step {
						return nil
					}
					v, _ := filepath.Glob(filepath.Join(anchorDir(s.dir), "pending-*"))
					stage = v[0]
					foreign = filepath.Join(stage, name)
					if _, e := os.Lstat(foreign); e == nil {
						catMust(t, os.Rename(foreign, filepath.Join(own, step+name)))
					}
					catMust(t, os.WriteFile(foreign, []byte("foreign"), 0600))
					before, _ = filepath.Glob(filepath.Join(stage, "*"))
					return nil
				})
				after, _ := filepath.Glob(filepath.Join(stage, "*"))
				if b, re := os.ReadFile(foreign); e == nil || re != nil || string(b) != "foreign" || len(after) < len(before) {
					t.Error("backup", e, "file", string(b), re, "left", len(after), "of", len(before))
				}
				if !strings.Contains(log.String(), "the unfinished backup copy was not removed") {
					t.Error("not logged")
				}
				catMust(t, os.RemoveAll(stage))
			})
		}
	}
}

// Something else can take a name between the last check and the removal.
func TestRemovalKeepsWhatTookTheName(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	here := filepath.Join(path, "name")
	for _, folder := range []bool{false, true} {
		make := func() *os.File {
			if folder {
				catMust(t, os.Mkdir(here, 0o700))
			} else {
				catMust(t, os.WriteFile(here, nil, 0o600))
			}
			f, e := os.Open(here)
			catMust(t, e)
			t.Cleanup(func() { f.Close() })
			return f
		}
		made := make()
		catMust(t, os.Rename(here, here+"-moved"))
		foreign := make()
		if e = removeExactly(dir, "name", made); !errors.Is(e, errUnsafePath) || !isExactly(dir, "name", foreign, new(int)) || !isExactly(dir, "name-moved", made, new(int)) {
			t.Fatal("folder", folder, e)
		}
		catMust(t, removeExactly(dir, "name", foreign))
		catMust(t, removeExactly(dir, "name-moved", made))
		if v, e := os.ReadDir(path); e != nil || len(v) != 0 {
			t.Fatal("left", v, e)
		}
	}
}

// A drive without the exclusive rename is refused before anything is copied to
// it, and nothing is removed there that can't be told apart for sure.
func TestDriveWithoutExclusiveRename(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	defer s.close()
	old, e := s.publish(ctx, time.Now(), nil)
	catMust(t, e)
	newest, e := s.publish(ctx, time.Now().Add(time.Minute), nil)
	catMust(t, e)
	names := func() (names []string) {
		v, e := os.ReadDir(anchorDir(s.dir))
		catMust(t, e)
		for _, v := range v {
			names = append(names, v.Name())
		}
		return names
	}
	before := names()
	renameExclusively = func(int, string, int, string, uint) error { return unix.EINVAL }
	defer func() { renameExclusively = unix.Renameat2 }()
	// One empty folder stays, however often this is tried.
	before = append([]string{firstStageName}, before...)
	log := captureFaultLog(t)
	for range 2 {
		_, e = s.publish(ctx, time.Now().Add(2*time.Minute), func(string) error { t.Fatal("something was written"); return nil })
		if snapshotFailure(e) != "unsafe-mount" || !slices.Equal(names(), before) || !strings.Contains(log.String(), "folder="+firstStageName) {
			t.Fatal(e, names())
		}
	}
	if e = s.prune(ctx, newest, 1, nil); !errors.Is(e, errDriveUnsupported) || !slices.Equal(names(), before) || !strings.Contains(log.String(), "folder="+old.name()+" reason=unsupported-drive") {
		t.Fatal(e, names(), log.String())
	}
	if e = partialOutput(s.dir, "report", func(io.Writer) error { t.Fatal("something was written"); return nil }); !errors.Is(e, errDriveUnsupported) || !strings.Contains(e.Error(), "report.check stays") || !pathExistsAt(s.dir, "report.check") {
		t.Fatal(e, names())
	}
	catMust(t, os.Remove(filepath.Join(anchorDir(s.dir), "report.check")))
	// With a drive that can do it, the folder becomes the next copy. A failed
	// attempt doesn't remove it, because it did not make it.
	renameExclusively = unix.Renameat2
	full, cancel := context.WithCancel(ctx)
	_, e = s.publish(full, time.Now().Add(3*time.Minute), func(step string) error {
		if step == "snapshot-copied" {
			cancel()
		}
		return nil
	})
	if left := names(); e == nil || len(left) != len(before) || !strings.HasPrefix(left[0], "pending-") || left[0] == firstStageName {
		t.Fatal(e, left)
	}
	_, e = s.publish(ctx, time.Now().Add(4*time.Minute), nil)
	catMust(t, e)
}

// What was put into the place of the empty folder is neither used nor removed.
func TestFirstStageKeepsWhatIsThere(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	file := filepath.Join(anchorDir(s.dir), firstStageName, "foreign")
	catMust(t, os.MkdirAll(filepath.Dir(file), 0o700))
	catMust(t, os.WriteFile(file, []byte("foreign"), 0o600))
	_, e = s.publish(t.Context(), time.Now(), nil)
	catMust(t, e)
	assertUpgradeBytes(t, file, []byte("foreign"))
	// So does an empty folder that has another name than the reserved one.
	other := filepath.Join(anchorDir(s.dir), "pending-"+strings.Repeat("a", 32))
	catMust(t, os.Mkdir(other, 0o700))
	_, e = s.publish(t.Context(), time.Now(), nil)
	catMust(t, e)
	if entries, e := os.ReadDir(other); e != nil || len(entries) != 0 {
		t.Fatal(entries, e)
	}
}

// The error of a report says which file stays and in which state it is.
func TestReportNamesWhatStays(t *testing.T) {
	defer func() { renameExclusively, openUnnamed, syncFolder = unix.Renameat2, unix.Openat, (*os.File).Sync }()
	r, _, _ := syntheticArchive(t)
	expected, e := newScratchIndex(t.Context(), expectedMediaIndexDDL)
	catMust(t, e)
	defer expected.Close()
	none := func(int, string, int, uint32) (int, error) { return -1, unix.EOPNOTSUPP }
	unsynced := func(*os.File) error { return unix.EIO }
	for i, c := range []struct {
		open   func(int, string, int, uint32) (int, error)
		rename func(int, string, int, string, uint) error
		sync   func(*os.File) error
		stays  string
	}{
		{none, func(int, string, int, string, uint) error { return unix.EINVAL }, (*os.File).Sync, "report.check stays; " + outputEmpty},
		{none, unix.Renameat2, unsynced, "report stays; " + outputUncertain},
		{unix.Openat, unix.Renameat2, unsynced, "report stays; " + outputUncertain},
		{none, func(a int, from string, b int, to string, flags uint) error {
			if from != "report.check" { // neither published nor removed
				return unix.EIO
			}
			return unix.Renameat2(a, from, b, to, flags)
		}, (*os.File).Sync, "report.partial stays; " + outputIncomplete},
	} {
		path := privateTestDir(t, filepath.Join(t.TempDir(), "report"))
		dir, e := openAbsoluteDir(path)
		catMust(t, e)
		observed, e := inventoryTreeWithExpected(t.Context(), dir, expected)
		catMust(t, e)
		renameExclusively, openUnnamed, syncFolder = c.rename, c.open, c.sync
		e = publishInventoryReport(t.Context(), dir, "report", inventoryReportHeader{Type: "header", Version: 1}, expected, observed, currentArchivePermissions("private"), r.catalogue)
		if text := InventoryReportDiagnostic(e); e == nil || !strings.Contains(text, c.stays) || strings.Contains(text, "NFS") != (i == 0) || strings.Contains(text, "no complete report") != (i == 3) || !pathExistsAt(dir, strings.Fields(c.stays)[0]) {
			t.Error(i, e)
		}
		if i == 0 { // the next attempt doesn't use what is there, even if it is empty
			for _, content := range []string{"", "foreign"} {
				check := filepath.Join(path, "report.check")
				catMust(t, os.WriteFile(check, []byte(content), 0o600))
				renameExclusively = unix.Renameat2
				e = publishInventoryReport(t.Context(), dir, "report", inventoryReportHeader{Type: "header", Version: 1}, expected, observed, currentArchivePermissions("private"), r.catalogue)
				if text := InventoryReportDiagnostic(e); !strings.Contains(text, "report.check is in the way") || pathExistsAt(dir, "report") || pathExistsAt(dir, "report.partial") {
					t.Error(text)
				}
				assertUpgradeBytes(t, check, []byte(content))
			}
		}
		if i == 1 || i == 2 { // the next attempt doesn't deny what is there
			before, e := os.ReadFile(filepath.Join(path, "report"))
			catMust(t, e)
			e = publishInventoryReport(t.Context(), dir, "report", inventoryReportHeader{Type: "header", Version: 1}, expected, observed, currentArchivePermissions("private"), r.catalogue)
			if text := InventoryReportDiagnostic(e); !strings.HasPrefix(text, "report exists already") || strings.Contains(text, "no complete report") {
				t.Error(i, text)
			}
			assertUpgradeBytes(t, filepath.Join(path, "report"), before)
			if e = CompareCatalogueSnapshotInventory(t.Context(), path, path, filepath.Join(path, "report")); !strings.HasPrefix(InventoryReportDiagnostic(e), "report exists already") {
				t.Error(i, e)
			}
		}
		observed.close()
		dir.Close()
	}
}

// If an entry can't get its name back, the log and the error say the present one.
func TestRemovalSaysPresentName(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	here := filepath.Join(path, "name")
	catMust(t, os.MkdirAll(filepath.Join(here, "foreign"), 0o700))
	made, e := os.Open(here)
	catMust(t, e)
	defer made.Close()
	defer func() { renameExclusively = unix.Renameat2 }()
	renames := 0
	renameExclusively = func(a int, from string, b int, to string, flags uint) error {
		if renames++; renames == 2 {
			return unix.EIO
		}
		return unix.Renameat2(a, from, b, to, flags)
	}
	log := captureFaultLog(t)
	e = removeExactly(dir, "name", made)
	present := presentName("name", e)
	if e == nil || !strings.HasPrefix(present, "removing-") || !isExactly(dir, present, made, new(int)) || !strings.Contains(log.String(), "present="+present) {
		t.Fatal(e, present, log.String())
	}
}

// A file under its final name is always complete, whatever interrupts it.
func TestPartialOutputNamesOnlyWholeFiles(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	write := func(w io.Writer) error {
		if pathExistsAt(dir, "report") || !pathExistsAt(dir, "report.partial") {
			t.Fatal("named before it is complete")
		}
		_, e := w.Write([]byte("whole"))
		return e
	}
	failing := errors.New("synthetic")
	if e = partialOutput(dir, "report", func(w io.Writer) error { return errors.Join(write(w), failing) }); !errors.Is(e, failing) {
		t.Fatal(e)
	}
	if v, e := os.ReadDir(path); e != nil || len(v) != 0 {
		t.Fatal("left", v, e)
	}
	// What somebody else put there meanwhile stays, and is not called a report.
	foreign := filepath.Join(path, "report.partial")
	e = partialOutput(dir, "report", func(io.Writer) error {
		return errors.Join(os.Remove(foreign), os.WriteFile(foreign, []byte("foreign"), 0o600), failing)
	})
	if kept := (keptOutput{}); !errors.Is(e, failing) || errors.As(e, &kept) {
		t.Fatal(e)
	}
	assertUpgradeBytes(t, foreign, []byte("foreign"))
	catMust(t, os.Remove(foreign))
	catMust(t, partialOutput(dir, "report", write))
	if b, e := os.ReadFile(filepath.Join(path, "report")); e != nil || string(b) != "whole" || pathExistsAt(dir, "report.partial") {
		t.Fatal(string(b), e)
	}
	if e = partialOutput(dir, "report", write); !errors.Is(e, errOccupied) {
		t.Fatal("replaced", e)
	}
}

// One old copy that can't be removed doesn't keep the others from being removed.
func TestPruneGoesOnAfterFailure(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	var copies []snapshotManifest
	for i := range 4 {
		m, e := s.publish(ctx, time.Now().Add(time.Duration(i)*time.Minute), nil)
		catMust(t, e)
		copies = append(copies, m)
	}
	defer func() { renameExclusively = unix.Renameat2 }()
	refused := 0
	renameExclusively = func(a int, from string, b int, to string, flags uint) error {
		if from == copies[0].name() || from == copies[1].name() {
			refused++
			return unix.EACCES
		}
		return unix.Renameat2(a, from, b, to, flags)
	}
	if e = s.prune(ctx, copies[3], 1, nil); !errors.Is(e, errSnapshotPrune) || refused != 2 {
		t.Fatal(e, refused)
	}
	for i, m := range copies {
		if pathExistsAt(s.dir, m.name()) == (i == 2) {
			t.Fatal("copy", i)
		}
	}
}

// The health of the backup is asked while the catalogue is in use, and start
// holds its lock while it waits for the catalogue.
func TestBackupHealthWaitsForNothing(t *testing.T) {
	s := &snapshotScheduler{ctx: t.Context()}
	now := time.Now()
	s.began(errors.New("synthetic"), now)
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := make(chan bool, 1)
	go func() { answer <- s.stuck(now.Add(time.Hour)) }()
	select {
	case stuck := <-answer:
		if !stuck {
			t.Fatal("not reported")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waits for the lock")
	}
}

// A report is published from the open file, or refused if its name is taken.
func TestWholeOutputPublishesOnlyItsFile(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	for i, output := range []func(*os.File, string, func(io.Writer) error) error{wholePrivateOutput, namedPrivateOutput} {
		for _, taken := range []bool{false, true} {
			name := fmt.Sprint("report-", i, taken)
			file := filepath.Join(path, name)
			e = output(dir, name, func(w io.Writer) error {
				if taken {
					_ = os.Remove(file)
					catMust(t, os.WriteFile(file, []byte("foreign"), 0o600))
				}
				_, e := io.WriteString(w, "own")
				return e
			})
			want := "own"
			if taken {
				want = "foreign"
			}
			if b, re := os.ReadFile(file); taken == (e == nil) || re != nil || string(b) != want {
				t.Error(name, e, string(b), re)
			}
		}
	}
}

func TestCreatedFilesKeepForeignFiles(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	stop := errors.New("synthetic")
	for _, replaced := range []bool{false, true} {
		e = namedPrivateOutput(dir, "file", func(io.Writer) error {
			if replaced {
				catMust(t, os.Remove(filepath.Join(path, "file")))
				catMust(t, os.WriteFile(filepath.Join(path, "file"), []byte("foreign"), 0600))
			}
			return stop
		})
		b, re := os.ReadFile(filepath.Join(path, "file"))
		if !errors.Is(e, stop) || replaced != (re == nil && string(b) == "foreign") {
			t.Fatal(replaced, e, string(b), re)
		}
	}
}

// A folder that still holds something keeps its name.
func TestRemovalKeepsFilledFolder(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	catMust(t, os.MkdirAll(filepath.Join(path, "name", "foreign"), 0o700))
	made, e := os.Open(filepath.Join(path, "name"))
	catMust(t, e)
	defer made.Close()
	if e = removeExactly(dir, "name", made); e == nil || !isExactly(dir, "name", made, new(int)) {
		t.Fatal(e)
	}
}

// Once the removal of an older copy has begun, stopping the backup leaves no
// part of it behind.
func TestStoppedPruneLeavesNoPart(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	now := time.Now()
	for i, at := range []string{"snapshot-prune-renamed", "snapshot-prune-database", "snapshot-prune-settings", "snapshot-prune-manifest"} {
		now = now.Add(time.Minute)
		_, e = s.publish(ctx, now, nil)
		catMust(t, e)
		now = now.Add(time.Minute)
		next, e := s.publish(ctx, now, nil)
		catMust(t, e)
		stop, cancel := context.WithCancel(ctx)
		reached := false
		_ = s.prune(stop, next, 1, func(v string) error {
			if v == at {
				reached = true
				cancel()
			}
			return nil
		})
		cancel()
		if e = s.prune(ctx, next, 1, nil); e != nil || !reached {
			t.Fatal(i, at, reached, e)
		}
		if v, _ := filepath.Glob(filepath.Join(anchorDir(s.dir), "*")); len(v) != 3 {
			t.Fatal(at, v)
		}
	}
	// What an interruption did leave is named, unless it is foreign.
	catMust(t, os.Mkdir(filepath.Join(anchorDir(s.dir), "pruning-"+strings.Repeat("a", 32)), 0o700))
	catMust(t, os.Mkdir(filepath.Join(anchorDir(s.dir), "pending-foreign"), 0o700))
	next, e := s.publish(ctx, now.Add(time.Minute), nil)
	catMust(t, e)
	log := captureFaultLog(t)
	if e = s.prune(ctx, next, 1, nil); !errors.Is(e, errSnapshotPrune) || !strings.Contains(log.String(), "unfinished=2 folders=pruning-"+strings.Repeat("a", 32)+"\n") {
		t.Fatal(e, log.String())
	}
}

// A backup that can't even begin is reported after an hour, not at once.
func TestBackupThatNeverBegins(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	v := archivedState{t, r, id}
	s := newSnapshotScheduler(ctx, r, t.TempDir(), false)
	v.write(`INSERT INTO catalogue_backup_policy(singleton,enabled,weekdays,minute_of_day,timezone,retain_count,next_due,last_attempt,last_success,result,scheduled_result) VALUES(1,1,127,300,'UTC',3,1000,900,950,'success','success')`)
	v.write(`CREATE TRIGGER failing BEFORE UPDATE ON catalogue_backup_policy BEGIN SELECT RAISE(ABORT,'failing'); END`)
	log := captureFaultLog(t)
	now := time.Now()
	state := func(at time.Time) (state string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return readGlobalNotificationEvidence(ctx, q, storageNotificationSnapshot{noBackup: s.stuck(at)}, notificationHealthy, true, func(_, rule string, o notificationObservation) error {
				if rule == "snapshot" {
					state = o.state
				}
				return nil
			})
		}))
		return state
	}
	for _, after := range []time.Duration{0, 30 * time.Minute, 59 * time.Minute, time.Hour} {
		_, e := s.start(ctx, now.Add(after), false)
		if e == nil {
			t.Fatal("begun")
		}
		s.began(e, now.Add(after))
		if got, want := state(now.Add(after)), notificationHealthy.state; after < time.Hour && got != want || after == time.Hour && got != "active" {
			t.Fatal(after, got)
		}
	}
	if n := strings.Count(log.String(), "a scheduled backup can't begin yet"); n != 2 {
		t.Fatal("logged", n)
	}
	if s.began(nil, now); s.stuck(now.Add(2 * time.Hour)) {
		t.Fatal("still reported")
	}
}

// Only a drive or container that can't write files without a name gets another
// way. Any other error ends the attempt. In a removed folder some file systems
// still create the file and refuse its name, where the other way fails as well.
func TestUnnamedOutputEndsWithOtherErrors(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	catMust(t, os.Remove(path))
	if done, e := unnamedOutput(dir, "report", func(io.Writer) error { return nil }); e == nil || !done && !errors.Is(e, unix.ENOENT) {
		t.Fatal(done, e)
	}
	for _, e := range []error{unix.ENOSPC, unix.EMFILE, unix.EIO, unix.EDQUOT, nil} {
		if lacks(e, unix.EOPNOTSUPP, unix.EINVAL) {
			t.Error(e)
		}
	}
	if !lacks(&os.PathError{Err: unix.EINVAL}, unix.EOPNOTSUPP, unix.EINVAL) {
		t.Error("not recognized")
	}
}

// Where others can change names, nothing is removed.
func TestRemovalNeedsPrivateFolder(t *testing.T) {
	path := privateTestDir(t, filepath.Join(t.TempDir(), "output"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	catMust(t, os.WriteFile(filepath.Join(path, "name"), nil, 0o600))
	made, e := os.Open(filepath.Join(path, "name"))
	catMust(t, e)
	defer made.Close()
	for _, mode := range []os.FileMode{0o770, 0o700} {
		catMust(t, os.Chmod(path, mode))
		e = removeExactly(dir, "name", made)
		if stays := pathExistsAt(dir, "name"); stays != (mode == 0o770) || stays != errors.Is(e, errUnsafePath) {
			t.Fatal(mode, e)
		}
	}
}

// If a backup fails after its copy got its name, the log says which one it is.
func TestFailedBackupNamesItsCopy(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s, e := openSnapshotStore(r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	catMust(t, e)
	defer s.close()
	for _, point := range []string{"snapshot-verified", "snapshot-renamed", "snapshot-durable", ""} {
		log := captureFaultLog(t)
		_, e = s.publish(t.Context(), time.Now(), func(step string) error {
			if step == point {
				return errors.New("synthetic")
			}
			return nil
		})
		named := strings.Contains(log.String(), "its copy may be there")
		if (e == nil) != (point == "") || named != (point == "snapshot-renamed" || point == "snapshot-durable") {
			t.Fatal(point, e, log.String())
		}
	}
}

// The result of a backup that the drive refuses is stored and shown.
func TestRefusedDriveIsStored(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	renameExclusively = func(int, string, int, string, uint) error { return unix.EINVAL }
	defer func() { renameExclusively = unix.Renameat2 }()
	s := &snapshotScheduler{archive: r, path: privateTestDir(t, filepath.Join(t.TempDir(), "backup")), ctx: t.Context()}
	if _, e := s.start(t.Context(), time.Now(), true); e != nil {
		t.Fatal(e)
	}
	s.wg.Wait()
	var result string
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT result FROM catalogue_backup_policy`).Scan(&result)
	}))
	if result != "unsafe-mount" || !strings.Contains(snapshotResultText(result), "NFS") {
		t.Fatal(result)
	}
}

// Every reason for a failed backup is one that the catalogue can store.
func TestBackupFailuresCanBeStored(t *testing.T) {
	for _, e := range []error{errBudget, errUnsafePath, errDriveUnsupported, context.Canceled, context.DeadlineExceeded, errSnapshotPrune, errors.New("synthetic")} {
		if v := snapshotFailure(e); !slices.Contains(catalogueBackupResults, v) {
			t.Error(e, v)
		}
	}
}
