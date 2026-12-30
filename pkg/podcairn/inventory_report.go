package podcairn

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var errInventoryReport = errors.New("inventory report unavailable or incomplete")

type inventoryReportHeader struct {
	Type                    string `json:"type"`
	Version                 int    `json:"version"`
	ArchiveID               string `json:"archive_id"`
	SchemaVersion           int    `json:"schema_version"`
	SchemaSHA256            string `json:"schema_sha256"`
	SnapshotID              string `json:"snapshot_id"`
	SnapshotManifestSHA256  string `json:"snapshot_manifest_sha256"`
	SnapshotCatalogueSHA256 string `json:"snapshot_catalogue_sha256"`
	SnapshotCreatedAt       int64  `json:"snapshot_created_at_unix_ms"`
	MediaMount              uint64 `json:"media_mount_id"`
	StartedAt               int64  `json:"started_at_unix_ms"`
}

type inventoryReportFooter struct {
	Type       string                `json:"type"`
	FinishedAt int64                 `json:"finished_at_unix_ms"`
	Complete   bool                  `json:"report_complete"`
	Counts     inventoryReportCounts `json:"counts"`
}

func inventoryMountReadOnly(dir *os.File) bool {
	var fs unix.Statfs_t
	return unix.Fstatfs(int(dir.Fd()), &fs) == nil && fs.Flags&unix.ST_RDONLY != 0
}

func lockSnapshotReadOnly(dir *os.File) (*os.File, error) {
	f, err := openRegularAt(dir, archiveLock, unix.O_RDONLY, 0)
	if err != nil {
		return nil, errInventoryReport
	}
	if !privateRegular(f) || unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
		f.Close()
		return nil, errInventoryReport
	}
	return f, nil
}

func snapshotManifestDigest(dir *os.File) (string, error) {
	b, err := privateInput(dir, catalogueSnapshotManifest, 4096)
	if err != nil {
		return "", errInventoryReport
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// CompareCatalogueSnapshotInventory emits a private JSONL comparison of one
// exact catalogue snapshot against a separately retained media root. Both
// inputs must be on read-only mounts; output is no-clobber and atomically
// published in a different private directory/mount.
func CompareCatalogueSnapshotInventory(ctx context.Context, snapshotPath, mediaPath, outputPath string) error {
	if ctx == nil || ctx.Err() != nil || snapshotPath == "" || mediaPath == "" || outputPath == "" {
		return errInventoryReport
	}
	// Before the comparison, which can take hours.
	if _, e := os.Lstat(outputPath); e == nil && visibleComponent(filepath.Base(outputPath)) {
		return errors.Join(errInventoryReport, reportExists(filepath.Base(outputPath)))
	}
	snapshot, err := openAbsoluteDir(snapshotPath)
	if err != nil {
		return errInventoryReport
	}
	defer snapshot.Close()
	media, err := openAbsoluteDir(mediaPath)
	if err != nil {
		return errInventoryReport
	}
	defer media.Close()
	if !ownedPrivateDir(snapshot) || !inventoryMountReadOnly(snapshot) || !inventoryMountReadOnly(media) || !ownedMediaDirectory(media) {
		return errInventoryReport
	}
	snapshotMount, err := mountIdentity(snapshot)
	if err != nil {
		return errInventoryReport
	}
	parent, err := openAbsoluteDir(filepath.Dir(snapshotPath))
	if err != nil {
		return errInventoryReport
	}
	defer parent.Close()
	// The lock and owner belong to the same qualified read-only namespace
	// as the actual candidate, not an independently mounted child of a
	// writable or differently bound parent.
	if !ownedPrivateDir(parent) || !inventoryMountReadOnly(parent) {
		return errInventoryReport
	}
	child, err := openChildDir(parent, filepath.Base(snapshotPath))
	if err != nil {
		return errInventoryReport
	}
	bound := sameSnapshotDirectory(child, snapshot)
	child.Close()
	if !bound {
		return errInventoryReport
	}
	lock, err := lockSnapshotReadOnly(parent)
	if err != nil {
		return err
	}
	defer lock.Close()
	var manifest snapshotManifest
	if readSnapshotJSON(snapshot, catalogueSnapshotManifest, &manifest) != nil || !snapshotCandidateName(filepath.Base(snapshotPath)) || manifest.name() != filepath.Base(snapshotPath) {
		return errInventoryReport
	}
	var owner snapshotOwner
	if readSnapshotJSON(parent, snapshotOwnerFile, &owner) != nil || !validSnapshotOwner(owner, manifest.ArchiveID) || owner.TaskID != manifest.TaskID {
		return errInventoryReport
	}
	cat, err := openCatalogueMode(ctx, snapshot, manifest.ArchiveID, false, true)
	if err != nil {
		return errInventoryReport
	}
	defer cat.Close()
	var permissions archivePermissions
	if err = cat.read(ctx, func(q *sql.Conn) error {
		var e error
		permissions, e = readArchivePermissions(ctx, q)
		return e
	}); err != nil || !permissions.valid() {
		return errInventoryReport
	}
	verified, err := readCatalogueSnapshot(ctx, snapshot, manifest.ArchiveID, permissions)
	if err != nil || verified != manifest {
		return errInventoryReport
	}
	mediaMount, err := mountIdentity(media)
	if err != nil {
		return errInventoryReport
	}
	if !permissions.directory(media) {
		return errInventoryReport
	}
	private, err := openChildDir(media, archivePrivate)
	if err != nil || !ownedPrivateDir(private) {
		if private != nil {
			private.Close()
		}
		return errInventoryReport
	}
	defer private.Close()
	writerLock, err := lockSnapshotReadOnly(private)
	if err != nil {
		return err
	}
	defer writerLock.Close()
	archiveID, err := readArchiveID(private)
	if err != nil || archiveID != manifest.ArchiveID {
		return errInventoryReport
	}
	expected, err := snapshotExpectedMediaIndex(ctx, cat, permissions)
	if err != nil {
		return errInventoryReport
	}
	defer expected.Close()
	observed, err := inventoryTreeWithExpected(ctx, media, expected)
	if err != nil {
		return errInventoryReport
	}
	defer observed.close()
	manifestHash, err := snapshotManifestDigest(snapshot)
	if err != nil {
		return errInventoryReport
	}
	outputAbs, err := filepath.Abs(outputPath)
	if err != nil || !filepath.IsAbs(outputPath) {
		return errInventoryReport
	}
	outputDir, err := openAbsoluteDir(filepath.Dir(outputAbs))
	if err != nil {
		return errInventoryReport
	}
	defer outputDir.Close()
	if !ownedPrivateDir(outputDir) || !safeComponent(filepath.Base(outputAbs)) || pathWithin(snapshotPath, outputAbs) || pathWithin(mediaPath, outputAbs) {
		return errInventoryReport
	}
	outputMount, err := mountIdentity(outputDir)
	if err != nil || outputMount == snapshotMount || outputMount == observed.Mount || outputMount == mediaMount {
		return errInventoryReport
	}
	return publishInventoryReport(ctx, outputDir, filepath.Base(outputAbs), inventoryReportHeader{
		Type: "header", Version: 1, ArchiveID: manifest.ArchiveID, SchemaVersion: manifest.SchemaVersion,
		SchemaSHA256: manifest.SchemaSHA256, SnapshotID: manifest.SnapshotID,
		SnapshotManifestSHA256: manifestHash, SnapshotCatalogueSHA256: manifest.SHA256,
		SnapshotCreatedAt: manifest.CreatedAt, MediaMount: mediaMount, StartedAt: time.Now().UTC().UnixMilli(),
	}, expected, observed, permissions, cat)
}

// InventoryReportDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func InventoryReportDiagnostic(e error) string {
	var kept keptOutput
	errors.As(e, &kept)
	if kept.state == outputUncertain {
		return "the report is written; " + kept.Error()
	}
	text := "the comparison did not finish; there is no complete report"
	var exists reportExists
	found, unsupported := errors.As(e, &exists), errors.Is(e, errDriveUnsupported)
	if found {
		text = exists.Error()
	}
	if unsupported {
		drive := "the drive can’t rename without the risk of replacing files, as with NFS; write the report to another one"
		if found {
			text += "; " + drive
		} else {
			text = drive
		}
	}
	var other reportInTheWay
	if errors.As(e, &other) {
		text += "; " + other.Error()
	} else if kept.name != "" {
		text += "; " + kept.Error()
	}
	return text
}

// reportExists says nothing about what is in it, which was not looked at.
type reportExists string

func (n reportExists) Error() string {
	return string(n) + " exists already and was not replaced; look whether it is the report of an earlier run, or write to another name"
}

type reportInTheWay string

func (n reportInTheWay) Error() string {
	return string(n) + " is in the way; it is no complete report, or not from PodCairn"
}

func publishInventoryReport(ctx context.Context, dir *os.File, name string, header inventoryReportHeader, expected *sql.DB, observed treeInventory, permissions archivePermissions, cat *catalogue) error {
	if !visibleComponent(name) {
		return errInventoryReport
	}
	occupied := func() bool {
		var st unix.Stat_t
		return unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
	}
	if occupied() {
		return errors.Join(errInventoryReport, reportExists(name))
	}
	write := func(w io.Writer) error {
		buf := bufio.NewWriterSize(w, 32<<10)
		if e := errors.Join(writeInventoryReport(ctx, json.NewEncoder(buf), header, expected, observed, permissions, cat), buf.Flush(), ctx.Err()); e != nil {
			return e
		}
		return cat.checkFile()
	}
	done, e := unnamedOutput(dir, name, write)
	if !done {
		e = partialOutput(dir, name, write)
	}
	if e == nil {
		return nil
	}
	result := errInventoryReport
	if errors.Is(e, errDriveUnsupported) {
		result = errors.Join(result, errDriveUnsupported)
	}
	var kept keptOutput
	errors.As(e, &kept)
	if kept.state != outputUncertain && occupied() { // it came meanwhile
		result = errors.Join(result, reportExists(name))
	}
	if kept.name != "" {
		return errors.Join(result, kept)
	}
	for _, other := range []string{name + ".partial", name + ".check"} {
		if !done && pathExistsAt(dir, other) {
			return errors.Join(result, reportInTheWay(other))
		}
	}
	return result
}

func writeInventoryReport(ctx context.Context, enc *json.Encoder, header inventoryReportHeader, expected *sql.DB, observed treeInventory, permissions archivePermissions, cat *catalogue) error {
	if err := enc.Encode(header); err != nil {
		return err
	}
	counts, err := compareSnapshotInventory(ctx, expected, observed, permissions, func(row inventoryReportRow) error { return enc.Encode(row) })
	if err != nil {
		return err
	}
	var unresolved int64
	if err = cat.read(ctx, func(q *sql.Conn) error {
		for _, table := range []string{"intents", "deletion_intents", "artwork_intents", "protected_promotions", "companion_file_intents", "companion_file_repairs", "companion_removals", "staging_holds"} {
			var present int64
			if e := q.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&present); e != nil {
				return e
			}
			unresolved += present
		}
		return nil
	}); err != nil {
		return err
	}
	if unresolved != 0 {
		if err = enc.Encode(inventoryReportRow{Type: "state", Class: "recovery", Status: "unknown", Reason: "unresolved-physical-transactions"}); err != nil {
			return err
		}
	}
	return enc.Encode(inventoryReportFooter{Type: "footer", FinishedAt: time.Now().UTC().UnixMilli(), Complete: unresolved == 0, Counts: counts})
}

type inventoryReportRow struct {
	Type         string `json:"type"`
	Class        string `json:"class"`
	ID           string `json:"id,omitempty"`
	Path         string `json:"path,omitempty"`
	Status       string `json:"status,omitempty"`
	Reason       string `json:"reason,omitempty"`
	ExpectedSize int64  `json:"expected_size,omitempty"`
	ExpectedSHA  string `json:"expected_sha256,omitempty"`
	ObservedSize int64  `json:"observed_size,omitempty"`
	ObservedSHA  string `json:"observed_sha256,omitempty"`
	ByteStatus   string `json:"byte_status,omitempty"`
	Ownership    string `json:"ownership,omitempty"`
}

type inventoryReportCounts struct {
	Matched                int64 `json:"matched"`
	Missing                int64 `json:"missing"`
	Mismatch               int64 `json:"mismatch"`
	Unknown                int64 `json:"unknown"`
	Unmatched              int64 `json:"unmatched"`
	MissingDirectories     int64 `json:"missing_directories"`
	UnqualifiedDirectories int64 `json:"unqualified_directories"`
}

type inventoryReportEmit func(inventoryReportRow) error

// A readable directory can have incorrect ownership or profile. Keep that
// namespace evidence separate from the digest evidence of its descendants.
func reportDirectoryQualified(v inventoryEntry, p archivePermissions, mode uint32) bool {
	return v.Kind == "dir" && v.UID == p.uid && v.GID == p.gid && v.Mode == mode
}

func reportAncestorsQualified(ctx context.Context, observed treeInventory, p archivePermissions, path string) (bool, error) {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		v, found, err := observed.entry(ctx, dir)
		if err != nil {
			return false, err
		}
		mode := p.dirMode()
		if dir == archivePrivate || strings.HasPrefix(dir, archivePrivate+"/") {
			mode = privateDirMode
		}
		if !found || !reportDirectoryQualified(v, p, mode) {
			return false, nil
		}
	}
	return reportDirectoryQualified(observed.Root, p, p.dirMode()), nil
}

func compareSnapshotInventory(ctx context.Context, expected *sql.DB, observed treeInventory, p archivePermissions, emit inventoryReportEmit) (counts inventoryReportCounts, err error) {
	dirs, err := expected.QueryContext(ctx, `SELECT path,mode,required FROM expected_directory ORDER BY path`)
	if err != nil {
		return counts, err
	}
	for dirs.Next() {
		var path string
		var mode uint32
		var required bool
		if err = dirs.Scan(&path, &mode, &required); err != nil {
			dirs.Close()
			return counts, err
		}
		v, found, e := observed.entry(ctx, path)
		if e != nil {
			dirs.Close()
			return counts, e
		}
		row := inventoryReportRow{Type: "entry", Class: "directory", Path: path, Ownership: "uncertain"}
		if !found && required {
			row.Status, row.Reason = "missing", "expected-directory-absent"
			counts.MissingDirectories++
		} else if found && !reportDirectoryQualified(v, p, mode) {
			row.Status, row.Reason = "unknown", "directory-ownership-or-mode-evidence-differs"
			counts.UnqualifiedDirectories++
		} else {
			continue
		}
		if err = emit(row); err != nil {
			dirs.Close()
			return counts, err
		}
	}
	if err = dirs.Err(); err != nil {
		dirs.Close()
		return counts, err
	}
	if err = dirs.Close(); err != nil {
		return counts, err
	}
	rows, err := expected.QueryContext(ctx, `SELECT path,class,object_id,mode,size,sha256 FROM expected ORDER BY path`)
	if err != nil {
		return counts, err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			rows.Close()
			return counts, err
		}
		var path, class, id, digest string
		var mode uint32
		var size int64
		if err = rows.Scan(&path, &class, &id, &mode, &size, &digest); err != nil {
			rows.Close()
			return counts, err
		}
		v, found, lookupErr := observed.entry(ctx, path)
		if lookupErr != nil {
			rows.Close()
			return counts, lookupErr
		}
		row := inventoryReportRow{Type: "entry", Class: class, ID: id, Path: path, ExpectedSize: size, ExpectedSHA: digest}
		ancestors, e := reportAncestorsQualified(ctx, observed, p, path)
		if e != nil {
			rows.Close()
			return counts, e
		}
		qualified := found && v.Kind == "file" && v.UID == p.uid && v.GID == p.gid && v.Mode == mode && v.Links == 1 && v.Alias == "" && v.SHA256 != "" && ancestors
		row.Ownership = "uncertain"
		if qualified {
			row.Ownership = "qualified"
		}
		row.ByteStatus = "unknown"
		if found && v.Kind == "file" {
			row.ObservedSize, row.ObservedSHA = v.Size, v.SHA256
			if v.SHA256 != "" {
				row.ByteStatus = "mismatch"
				if v.Size == size && v.SHA256 == digest {
					row.ByteStatus = "matched"
				}
			}
		}
		switch {
		case !found:
			row.Status, row.ByteStatus, row.Reason = "missing", "missing", "expected-path-absent"
			counts.Missing++
		case v.Kind != "file":
			row.Status, row.Reason = "unknown", "expected-path-has-unexpected-type"
			counts.Unknown++
		case v.SHA256 == "":
			row.Status, row.Reason = "unknown", "expected-file-unreadable"
			counts.Unknown++
		case !qualified:
			row.Status, row.Reason = "unknown", "ownership-or-mode-evidence-differs"
			if !ancestors {
				row.Reason = "ancestor-directory-evidence-differs"
			}
			counts.Unknown++
		case row.ByteStatus == "mismatch":
			row.Status, row.Reason = "mismatch", "observed-bytes-differ-from-baseline"
			counts.Mismatch++
		default:
			row.Status = "matched"
			counts.Matched++
		}
		if err = emit(row); err != nil {
			rows.Close()
			return counts, err
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return counts, err
	}
	if err = rows.Close(); err != nil {
		return counts, err
	}
	err = observed.each(ctx, false, func(v inventoryEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var expectedPath bool
		if err := expected.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM expected WHERE path=?)`, v.Path).Scan(&expectedPath); err != nil {
			return err
		}
		if expectedPath || v.Path == archivePrivate+"/"+archiveLock || v.Path == archivePrivate+"/"+archiveSentinel {
			return nil
		}
		var expectedDir bool
		if err := expected.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM expected_directory WHERE path=?)`, v.Path).Scan(&expectedDir); err != nil {
			return err
		}
		if expectedDir {
			return nil
		}
		counts.Unmatched++
		return emit(inventoryReportRow{Type: "entry", Class: "unknown", Path: v.Path, Status: "unmatched", Reason: "path-not-in-snapshot-claims", ObservedSize: v.Size})
	})
	return counts, err
}
