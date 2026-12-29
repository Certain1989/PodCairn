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
	"strings"
	"testing"
	"time"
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
		if said := strings.Contains(log.String(), "the unfinished backup copy was not removed"); e == nil || said != c.stays {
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
