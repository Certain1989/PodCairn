package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

const (
	catalogueSnapshotRoot     = "/backup"
	catalogueSnapshotDir      = "catalogue"
	snapshotOwnerFile         = "snapshot-owner.json"
	catalogueSnapshotManifest = "snapshot.json"
	catalogueSnapshotVersion  = 3
	snapshotPages             = 128
	snapshotGrowth            = 64 << 20
	snapshotDuration          = 30 * time.Minute
)

var errCatalogueSnapshot = errors.New("catalogue snapshot unavailable or unverified")

// A namespace belongs to one logical archive and one task. It is not a
// backup of the deployment settings or a media ownership claim.
// A previously unknown nonempty namespace is never adopted.
type snapshotOwner struct {
	Version   int    `json:"version"`
	ArchiveID string `json:"archive_id"`
	TaskID    string `json:"task_id"`
}

type snapshotManifest struct {
	Version       int    `json:"version"`
	ArchiveID     string `json:"archive_id"`
	TaskID        string `json:"task_id"`
	SnapshotID    string `json:"snapshot_id"`
	CreatedAt     int64  `json:"created_at_unix_ms"`
	SchemaVersion int    `json:"schema_version"`
	SchemaSHA256  string `json:"schema_sha256"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	Settings      string `json:"settings_sha256"`
}

func (m snapshotManifest) name() string { return "snapshot-" + m.SnapshotID }

func writeSnapshotJSON(dir *os.File, name string, value any) error {
	return privateOutput(dir, name, snapshotJSON(value))
}

func snapshotJSON(value any) func(io.Writer) error {
	return func(w io.Writer) error { return json.NewEncoder(w).Encode(value) }
}

func readSnapshotJSON(dir *os.File, name string, value any) error {
	data, e := privateInput(dir, name, 4096)
	if e != nil || strictJSONDocument(data, value) != nil {
		return errCatalogueSnapshot
	}
	return nil
}

func validSnapshotOwner(v snapshotOwner, archiveID string) bool {
	return v.Version == catalogueSnapshotVersion && v.ArchiveID == archiveID && validRootBinding(v.ArchiveID) && validRootBinding(v.TaskID)
}

func sameSnapshotDirectory(a, b *os.File) bool {
	if !ownedPrivateDir(a) || !ownedPrivateDir(b) {
		return false
	}
	x, e := directoryIdentity(a)
	y, e2 := directoryIdentity(b)
	return e == nil && e2 == nil && x == y
}

type snapshotStore struct {
	archive         *archiveRoots
	path            string
	mountRequired   bool
	root, dir, lock *os.File
	owner           snapshotOwner
}

func (s *snapshotStore) close() {
	if s.lock != nil {
		s.lock.Close()
	}
	if s.dir != nil {
		s.dir.Close()
	}
	if s.root != nil {
		s.root.Close()
	}
}

func openSnapshotStore(r *archiveRoots, path string, requireMount bool) (*snapshotStore, error) {
	if r == nil || r.catalogue == nil || r.catalogue.recoveryRequired() || !r.permissions.valid() || !validRootBinding(r.id) {
		return nil, errCatalogueSnapshot
	}
	root, e := externalRoot(path, r.config, r.media)
	if e != nil {
		return nil, e
	}
	s := &snapshotStore{archive: r, path: path, mountRequired: requireMount, root: root}
	fail := func(e error) (*snapshotStore, error) { s.close(); return nil, e }
	if requireMount {
		if _, e = qualifiedMount(root, path); e != nil {
			return fail(e)
		}
	}
	if pathExistsAt(root, catalogueSnapshotDir) {
		s.dir, e = openChildDir(root, catalogueSnapshotDir)
		if e != nil || !ownedPrivateDir(s.dir) {
			return fail(errUnsafePath)
		}
		s.lock, e = takeStableArchiveLock(s.dir, false)
		if e != nil {
			return fail(e)
		}
		if e = readSnapshotJSON(s.dir, snapshotOwnerFile, &s.owner); e != nil || !validSnapshotOwner(s.owner, r.id) {
			return fail(errCatalogueSnapshot)
		}
	} else {
		// Only a directory created by this invocation can receive new ownership.
		s.dir, e = mkdirOwned(root, catalogueSnapshotDir)
		if e != nil {
			return fail(e)
		}
		s.lock, e = takeStableArchiveLock(s.dir, true)
		if e != nil {
			return fail(e)
		}
		task, e := randomName("")
		if e != nil {
			return fail(e)
		}
		s.owner = snapshotOwner{catalogueSnapshotVersion, r.id, task}
		if e = writeSnapshotJSON(s.dir, snapshotOwnerFile, s.owner); e != nil {
			return fail(e)
		}
	}
	if e = s.check(); e != nil {
		return fail(e)
	}
	return s, nil
}

// A replaced/unmounted destination is not a reason to fall back into the
// container root or to keep publishing against a detached mount descriptor.
func (s *snapshotStore) check() error {
	root, e := externalRoot(s.path, s.archive.config, s.archive.media)
	if e != nil {
		return e
	}
	defer root.Close()
	if s.mountRequired {
		if _, e = qualifiedMount(root, s.path); e != nil {
			return e
		}
	}
	if !sameSnapshotDirectory(root, s.root) {
		return errUnsafePath
	}
	d, e := openChildDir(root, catalogueSnapshotDir)
	if e != nil {
		return e
	}
	defer d.Close()
	if !sameSnapshotDirectory(d, s.dir) {
		return errUnsafePath
	}
	lock, e := openRegularAt(d, archiveLock, unix.O_RDONLY, 0)
	if e != nil {
		return e
	}
	defer lock.Close()
	if !privateRegular(lock) || !privateRegular(s.lock) || !sameProbeObject(lock, s.lock) {
		return errUnsafePath
	}
	var v snapshotOwner
	if readSnapshotJSON(d, snapshotOwnerFile, &v) != nil || v != s.owner {
		return errCatalogueSnapshot
	}
	return nil
}

// An unfinished copy is never used again: it needs no journal on the disk, and
// it is written out as a whole afterwards.
func snapshotStageURI(stage *os.File) string {
	return strings.NewReplacer("DELETE", "MEMORY", "EXTRA", "OFF").Replace(catalogueURI(filepath.Join(anchorDir(stage), catalogueName), "rw"))
}

// SQLite's online backup API releases its source lock after each successful
// step. This independent read-only connection does not monopolize the live
// catalogue's mutex or its single checked writer connection. SQLite restarts
// the copying pass when a concurrent writer changes the source; bounded time
// and growth protect the destination, not a fixed total archive size.
func copyOnlineCatalogue(ctx context.Context, c *catalogue, stage *os.File, made createdFiles, limit int64, fault acquisitionFault) error {
	if c.recoveryRequired() || c.checkFile() != nil || limit <= 0 {
		return errCatalogueSnapshot
	}
	f, e := openRegularAt(stage, catalogueName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = made.add(catalogueName, f); e != nil {
		return e
	}
	// SQLite would take a journal under its name for one of its own.
	if !made.exactly(stage) {
		return errUnsafePath
	}
	db, e := cataloguePoolMode(filepath.Join(anchorDir(c.dir), catalogueName), "ro")
	if e != nil {
		return e
	}
	defer db.Close()
	q, e := checkedCatalogueConn(ctx, db)
	if e != nil {
		return e
	}
	defer q.Close()
	var pageSize int64
	if q.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize) != nil || pageSize <= 0 || pageSize > 65536 {
		return errCatalogueSnapshot
	}
	e = q.Raw(func(raw any) (result error) {
		b, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errCatalogueSnapshot
		}
		backup, e := b.NewBackup(snapshotStageURI(stage))
		if e != nil {
			return e
		}
		// Every save starts the copy again from the beginning. After a few times,
		// saves wait until it is complete, though for less time than a step that
		// is only recorded can wait. Everybody can read meanwhile.
		held, restarts, before, patience := false, 0, 0, 20*time.Second
		var until time.Time
		letGo := func() {
			if held {
				c.saving.Unlock()
				held = false
			}
		}
		defer letGo()
		defer func() { result = errors.Join(result, backup.Finish()) }()
		for {
			if held && time.Now().After(until) {
				letGo()
				restarts, patience = 0, min(2*patience, 80*time.Second)
			}
			if !held && restarts >= 5 {
				if !c.saving.lock(ctx) {
					return ctx.Err()
				}
				held, until = true, time.Now().Add(patience)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if c.recoveryRequired() {
				return errCatalogueSnapshot
			}
			more, e := backup.Step(snapshotPages)
			if e != nil {
				var se *sqlite.Error
				if !errors.As(e, &se) || (se.Code()&255 != 5 && se.Code()&255 != 6) {
					return e
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(25 * time.Millisecond):
					continue
				}
			}
			left := backup.Remaining()
			if before != 0 && left >= before {
				restarts++
			}
			before = left
			if int64(backup.PageCount()) > limit/pageSize {
				return errBudget
			}
			st, e := f.Stat()
			if e != nil || st.Size() > limit {
				return errBudget
			}
			if e = tripAcquisition(fault, "snapshot-step"); e != nil {
				return e
			}
			if !more {
				return nil
			}
			// Give a queued writer a chance to obtain SQLite's exclusive lock.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
	})
	if e != nil {
		return e
	}
	if ctx.Err() != nil || c.recoveryRequired() || c.checkFile() != nil || !privateRegular(f) || !catalogueHeaderOK(f) {
		return errCatalogueSnapshot
	}
	other, e := openRegularAt(stage, catalogueName, unix.O_RDONLY, 0)
	if e != nil {
		return e
	}
	defer other.Close()
	a, e := f.Stat()
	b, e2 := other.Stat()
	if e != nil || e2 != nil || !os.SameFile(a, b) || a.Size() <= 0 || a.Size() > limit {
		return errCatalogueSnapshot
	}
	return errors.Join(f.Sync(), stage.Sync())
}

func snapshotDBEvidence(ctx context.Context, dir *os.File, archiveID string, permissions archivePermissions) (snapshotManifest, error) {
	var v snapshotManifest
	if !ownedPrivateDir(dir) {
		return v, errUnsafePath
	}
	c, e := openCatalogueMode(ctx, dir, archiveID, false, true)
	if e != nil {
		return v, e
	}
	defer c.Close()
	e = c.read(ctx, func(q *sql.Conn) error {
		p, e := readArchivePermissions(ctx, q)
		if e != nil || p != permissions {
			return errUnsafePath
		}
		return nil
	})
	if e != nil {
		return v, e
	}
	if e = c.fullIntegrity(ctx); e != nil {
		return v, e
	}
	v.SchemaVersion = c.version
	v.SchemaSHA256, e = expectedSchemaDigest(ctx, c.version)
	if e != nil {
		return v, e
	}
	var st unix.Stat_t
	if unix.Fstat(int(c.file.Fd()), &st) != nil || st.Size <= 0 {
		return v, errCatalogueSnapshot
	}
	v.Size = st.Size
	v.SHA256, e = hashInventoryFile(ctx, dir, catalogueName, st, nil)
	if e != nil || c.checkFile() != nil {
		return v, errCatalogueSnapshot
	}
	return v, nil
}

// The saved operating preferences travel with the catalogue so that a move to
// another host keeps them. They hold no credentials or deployment settings.
func snapshotSettingsEvidence(ctx context.Context, dir *os.File, archiveID string) (string, error) {
	if _, e := readBackupLocalSettings(ctx, dir, archiveID); e != nil {
		return "", e
	}
	data, e := privateInput(dir, settingsName, settingsMaxBytes)
	if e != nil {
		return "", errCatalogueSnapshot
	}
	return catalogueDigest(data), nil
}

// Both the DB and its manifest must match. A filename is not evidence of
// ownership; directories containing extra files are never managed copies.
func readCatalogueSnapshot(ctx context.Context, dir *os.File, archiveID string, permissions archivePermissions) (snapshotManifest, error) {
	m, e := readSnapshotManifest(dir, archiveID)
	if e != nil {
		return m, e
	}
	actual, e := snapshotDBEvidence(ctx, dir, archiveID, permissions)
	if e == nil {
		actual.Settings, e = snapshotSettingsEvidence(ctx, dir, archiveID)
	}
	if e != nil || actual.Settings != m.Settings || actual.SchemaVersion != m.SchemaVersion || actual.SchemaSHA256 != m.SchemaSHA256 || actual.Size != m.Size || actual.SHA256 != m.SHA256 {
		return m, errCatalogueSnapshot
	}
	return m, nil
}

// readRetainedSnapshot decides whether a copy takes part in the rotation. This
// program cannot open the database of a copy that an earlier version wrote with
// a schema it no longer reads. That version verified the copy before it wrote
// the manifest, so unchanged bytes are the evidence here. Nothing is restored
// from such a copy: restoring uses readCatalogueSnapshot.
func readRetainedSnapshot(ctx context.Context, dir *os.File, archiveID string, permissions archivePermissions) (snapshotManifest, error) {
	m, e := readSnapshotManifest(dir, archiveID)
	if e != nil {
		return m, e
	}
	if m.SchemaVersion <= 0 || m.SchemaVersion > catalogueVersion || supportedCatalogueVersion(m.SchemaVersion) {
		return readCatalogueSnapshot(ctx, dir, archiveID, permissions)
	}
	f, e := openRegularAt(dir, catalogueName, unix.O_RDONLY, 0)
	if e != nil {
		return m, errCatalogueSnapshot
	}
	defer f.Close()
	var st unix.Stat_t
	if !privateRegular(f) || !catalogueHeaderOK(f) || unix.Fstat(int(f.Fd()), &st) != nil || st.Size != m.Size {
		return m, errCatalogueSnapshot
	}
	if version, e := catalogueHeaderVersion(f); e != nil || version != m.SchemaVersion {
		return m, errCatalogueSnapshot
	}
	if sum, e := hashInventoryFile(ctx, dir, catalogueName, st, nil); e != nil || sum != m.SHA256 {
		return m, errCatalogueSnapshot
	}
	if data, e := privateInput(dir, settingsName, settingsMaxBytes); e != nil || catalogueDigest(data) != m.Settings {
		return m, errCatalogueSnapshot
	}
	return m, nil
}

// readSnapshotManifest checks what a copy says about itself and that its
// directory holds exactly the three expected names.
func readSnapshotManifest(dir *os.File, archiveID string) (snapshotManifest, error) {
	var m snapshotManifest
	if !ownedPrivateDir(dir) || readSnapshotJSON(dir, catalogueSnapshotManifest, &m) != nil || m.Version != catalogueSnapshotVersion || m.ArchiveID != archiveID || !validRootBinding(m.TaskID) || !validRootBinding(m.SnapshotID) || m.CreatedAt <= 0 || m.CreatedAt > 253402300799999 {
		return m, errCatalogueSnapshot
	}
	d, e := openArchiveDir(anchorDir(dir))
	if e != nil {
		return m, e
	}
	defer d.Close()
	entries, e := d.ReadDir(4)
	if (e != nil && e != io.EOF) || len(entries) != 3 {
		return m, errCatalogueSnapshot
	}
	if extra, e := d.ReadDir(1); e != io.EOF || len(extra) != 0 {
		return m, errCatalogueSnapshot
	}
	for _, v := range entries {
		if v.Name() != catalogueName && v.Name() != settingsName && v.Name() != catalogueSnapshotManifest {
			return m, errCatalogueSnapshot
		}
	}
	return m, nil
}

// One verified, durable publication. An attempt that ends in order removes its
// own stage. After a crash the stage stays private and held; it cannot look
// like a completed snapshot or authorize retention pruning.
func (s *snapshotStore) publish(ctx context.Context, now time.Time, fault acquisitionFault) (_ snapshotManifest, result error) {
	var empty snapshotManifest
	ctx, cancel := context.WithTimeout(ctx, snapshotDuration)
	defer cancel()
	if e := s.check(); e != nil {
		return empty, e
	}
	st, e := s.archive.catalogue.file.Stat()
	if e != nil || st.Size() <= 0 {
		return empty, errCatalogueSnapshot
	}
	limit, e := checkedArchiveBytes(st.Size(), snapshotGrowth)
	if e != nil {
		return empty, e
	}
	need, e := checkedArchiveBytes(limit, limit, snapshotGrowth)
	if e != nil {
		return empty, e
	}
	release, e := reserveSharedDisk(s.dir, need)
	if e != nil {
		return empty, e
	}
	defer release()
	id, e := randomName("")
	if e != nil {
		return empty, e
	}
	pending := "pending-" + id
	first, stage, found, e := s.firstStage(ctx)
	if e != nil {
		if first != "" {
			snapshotStageStays(first) // it was made, but can't be used
		}
		return empty, e
	}
	defer stage.Close()
	// The complete copy gets its name with this operation. A drive without it
	// is refused before anything is copied to it. Nothing can be removed safely
	// there either, so the empty folder stays for the next attempt.
	if e = giveName(s.dir, first, pending); e != nil {
		snapshotStageStays(first)
		return empty, e
	}
	made := createdFiles{}
	defer made.close()
	interrupted := false // fault hooks model a killed process
	if inject := fault; inject != nil {
		fault = func(step string) error {
			e := inject(step)
			interrupted = interrupted || e != nil
			return e
		}
	}
	defer func() {
		if result != nil && !interrupted {
			s.discard(pending, stage, made, found)
		}
	}()
	if e = tripAcquisition(fault, "snapshot-stage"); e != nil {
		return empty, e
	}
	if e = copyOnlineCatalogue(ctx, s.archive.catalogue, stage, made, limit, fault); e != nil {
		return empty, e
	}
	if e = tripAcquisition(fault, "snapshot-copied"); e != nil {
		return empty, e
	}
	if e = s.archive.settings.copyTo(stage, made.output); e != nil {
		return empty, e
	}
	m, e := snapshotDBEvidence(ctx, stage, s.owner.ArchiveID, s.archive.permissions)
	if e != nil {
		return empty, e
	}
	if m.Settings, e = snapshotSettingsEvidence(ctx, stage, s.owner.ArchiveID); e != nil {
		return empty, e
	}
	m.Version, m.ArchiveID, m.TaskID, m.SnapshotID, m.CreatedAt = catalogueSnapshotVersion, s.owner.ArchiveID, s.owner.TaskID, id, now.UTC().UnixMilli()
	if m.CreatedAt <= 0 || m.CreatedAt > 253402300799999 {
		return empty, errCatalogueSnapshot
	}
	if e = made.output(stage, catalogueSnapshotManifest, snapshotJSON(m)); e != nil {
		return empty, e
	}
	checked, e := readCatalogueSnapshot(ctx, stage, s.owner.ArchiveID, s.archive.permissions)
	if e != nil || checked != m {
		return empty, errCatalogueSnapshot
	}
	if e = tripAcquisition(fault, "snapshot-verified"); e != nil {
		return empty, e
	}
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if e = s.check(); e != nil {
		return empty, e
	}
	current, e := openChildDir(s.dir, pending)
	if e != nil {
		return empty, e
	}
	same := sameSnapshotDirectory(current, stage)
	current.Close()
	if !same || !made.exactly(stage) {
		return empty, errUnsafePath
	}
	if e = giveName(s.dir, pending, m.name()); e != nil {
		return empty, e
	}
	// Only what was checked may keep the name of a complete copy.
	if !isExactly(s.dir, m.name(), stage, new(int)) || !made.exactly(stage) {
		if e = giveName(s.dir, m.name(), pending); e != nil {
			slog.Warn("a folder that PodCairn did not write has the name of a backup copy", "folder", m.name())
		}
		return empty, errUnsafePath
	}
	defer func() {
		if result != nil {
			slog.Warn("a backup did not complete, but its copy may be there", "folder", m.name())
		}
	}()
	if e = tripAcquisition(fault, "snapshot-renamed"); e != nil {
		return empty, e
	}
	if e = s.dir.Sync(); e != nil {
		return empty, e
	}
	if e = s.check(); e != nil {
		return empty, e
	}
	published, e := openChildDir(s.dir, m.name())
	if e != nil {
		return empty, e
	}
	defer published.Close()
	if !sameSnapshotDirectory(published, stage) {
		return empty, errUnsafePath
	}
	if e = tripAcquisition(fault, "snapshot-durable"); e != nil {
		return empty, e
	}
	return m, nil
}

const firstStageName = "pending-check"

// firstStage makes the folder of a copy, or takes an empty one that an earlier
// attempt left. So on a drive where nothing can be removed safely, there is never
// more than one of them, also if something else has the fixed name.
func (s *snapshotStore) firstStage(ctx context.Context) (name string, stage *os.File, found bool, e error) {
	name = firstStageName
	if pathExistsAt(s.dir, name) {
		if stage = s.emptyStage(name); stage != nil {
			return name, stage, true, nil
		}
		// It is something else.
		if e = s.scan(ctx, func(other string) error {
			if id, ok := strings.CutPrefix(other, "pending-"); ok && validRootBinding(id) {
				if stage = s.emptyStage(other); stage != nil {
					name = other
					return errStageFound
				}
			}
			return nil
		}); stage != nil {
			return name, stage, true, nil
		} else if e != nil {
			return "", nil, false, e
		}
		if name, e = randomName("pending-"); e != nil {
			return "", nil, false, e
		}
	}
	stage, e = mkdirOwned(s.dir, name)
	if errors.Is(e, errOccupied) {
		name = ""
	}
	return name, stage, false, e
}

var errStageFound = errors.New("an empty folder was found")

// emptyStage opens a folder that is empty and belongs to PodCairn.
func (s *snapshotStore) emptyStage(name string) *os.File {
	d, e := openChildDir(s.dir, name)
	if e != nil {
		return nil
	}
	if !ownedPrivateDir(d) || !emptyDirectory(d) {
		d.Close()
		return nil
	}
	return d
}

// discard removes the unpublished stage of this attempt. The directory is still
// open and must be the one under its name; a published or replaced one stays.
// One with a file that this attempt didn't make stays as it is, and so does the
// folder itself if this attempt found it.
func (s *snapshotStore) discard(pending string, stage *os.File, made createdFiles, found bool) {
	var v unix.Stat_t
	if unix.Fstatat(int(s.dir.Fd()), pending, &v, unix.AT_SYMLINK_NOFOLLOW) == unix.ENOENT {
		return // published, or gone already
	}
	current, e := openChildDir(s.dir, pending)
	same := e == nil && sameSnapshotDirectory(current, stage)
	current.Close()
	if !same || s.check() != nil || !made.exactly(stage) {
		snapshotStageStays(pending)
		return
	}
	for name := range made {
		if e = made.remove(stage, name); e != nil {
			break
		}
	}
	if e == nil && found {
		e = errUnsafePath
	} else if e == nil { // refuses a folder that isn't empty
		e = removeExactly(s.dir, pending, stage)
	}
	if e != nil {
		if pathExistsAt(s.dir, pending) {
			snapshotStageStays(pending)
		} else {
			snapshotStageStays(presentName(pending, e))
		}
		return
	}
	_ = s.dir.Sync()
}

func snapshotStageStays(pending string) {
	slog.Warn("the unfinished backup copy was not removed", "folder", pending)
}

func snapshotCandidateName(name string) bool {
	return strings.HasPrefix(name, "snapshot-") && validRootBinding(strings.TrimPrefix(name, "snapshot-"))
}

func (s *snapshotStore) read(ctx context.Context, name string) (snapshotManifest, error) {
	var m snapshotManifest
	if !snapshotCandidateName(name) {
		return m, errCatalogueSnapshot
	}
	d, e := openChildDir(s.dir, name)
	if e != nil {
		return m, e
	}
	defer d.Close()
	m, e = readRetainedSnapshot(ctx, d, s.owner.ArchiveID, s.archive.permissions)
	if e != nil || m.TaskID != s.owner.TaskID || m.name() != name {
		return m, errCatalogueSnapshot
	}
	return m, nil
}

// Do not render error strings from filesystem/SQLite operations in HTTP/logs.
func snapshotFailure(e error) string {
	switch {
	case errors.Is(e, errBudget):
		return "insufficient-space"
	case errors.Is(e, errUnsafePath) || errors.Is(e, errDriveUnsupported):
		return "unsafe-mount"
	case errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded):
		return "interrupted"
	default:
		return "snapshot-unverified"
	}
}

// snapshotResultText explains a recorded result to the owner.
func snapshotResultText(result string) string {
	switch result {
	case "never":
		return "No backup attempted yet"
	case "running":
		return "Backup running"
	case "success":
		return "Backup written and verified"
	case "retention-incomplete":
		return "Backup written and verified, but some older copies could not be checked or removed"
	case "insufficient-space":
		return "Failed: not enough free space on the backup volume"
	case "unsafe-mount":
		return "Failed: no private directory owned by the service is mounted at /backup, or its drive can't rename without replacing files, as with NFS"
	case "interrupted":
		return "Interrupted before it finished; the last good copy is kept"
	}
	return "Failed: the copy could not be verified; the last good copy is kept"
}
