package podcairn

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Current full archive bundle format; independent of the catalogue schema.
const backupBundleVersion = 4
const backupManifestName = "manifest.json"
const logicalExportName = "catalogue.jsonl"
const restoreMarker = "restore-pending"

// A provisional marker is evidence of an incompatible or incomplete restore,
// never permission to proceed or an object to remove.
func restorePending(dir *os.File) bool {
	return pathExistsAt(dir, restoreMarker) || pathExistsAt(dir, ".restore-pending")
}

type backupManifest struct {
	Version       int                      `json:"version"`
	Kind          string                   `json:"kind"`
	ArchiveID     string                   `json:"archive_id"`
	Trees         map[string]treeInventory `json:"trees"`
	LogicalSHA256 string                   `json:"logical_sha256,omitempty"`
	ConfigRoot    string                   `json:"config_root"`
	LocalSettings settingsBackupEvidence   `json:"local_settings"`
	Bootstrap     bootstrapEvidence        `json:"bootstrap"`
}

func privateOutput(dir *os.File, name string, write func(io.Writer) error) error {
	if !visibleComponent(name) {
		return errUnsafePath
	}
	f, e := openRegularAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return e
	}
	e = write(f)
	return errors.Join(e, f.Sync(), f.Close(), syncFolder(dir))
}

// commandOutput is privateOutput for a file that a command leaves to its user.
// Its error names what is known: another file has the name, this one is complete,
// or something of it may be there. Any other error is from before that, such as
// one of the system that refuses the file.
func commandOutput(dir *os.File, name string, write func(io.Writer) error) error {
	if !safeComponent(name) {
		return errUnsafePath
	}
	f, e := openRegularAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if errors.Is(e, unix.EEXIST) {
		return errOccupied
	}
	var refused unix.Errno
	if errors.As(e, &refused) {
		return e
	}
	if e == nil {
		e = errors.Join(write(f), f.Sync(), f.Close())
	}
	if e != nil {
		return errors.Join(e, keptOutput{name, outputIncomplete})
	}
	return syncOutput(dir, name)
}

// commandOutputDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func commandOutputDiagnostic(what string, e error) string {
	var kept keptOutput
	var refused unix.Errno
	switch {
	case errors.As(e, &kept) && kept.state == outputUncertain:
		return what + " is written completely, but may not outlast a power failure; check the disk"
	case errors.As(e, &kept):
		return what + " was not written completely, or not at all; don’t use a file that has its name now"
	case errors.Is(e, errOccupied):
		return what + " was not written, because its name is taken already; what has that name was not changed"
	case errors.As(e, &refused):
		return what + " was not written; check the owner, the permissions and the free space of its folder"
	}
	return what + " was not written"
}

func privateInput(dir *os.File, name string, max int64) ([]byte, error) {
	f, e := openRegularAt(dir, name, unix.O_RDONLY, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	if !privateRegular(f) {
		return nil, errUnsafePath
	}
	return readBounded(f, max)
}
func externalRoot(path string, roots ...*os.File) (*os.File, error) {
	d, e := openAbsoluteDir(path)
	if e != nil {
		return nil, e
	}
	fail := func() (*os.File, error) { d.Close(); return nil, errUnsafePath }
	if !ownedPrivateDir(d) {
		return fail()
	}
	// Reject same or overlapping directories, even through bind aliases.
	id, e := mountIdentity(d)
	if e != nil {
		return fail()
	}
	ids := []uint64{id}
	for _, r := range roots {
		m, e := mountIdentity(r)
		if e != nil {
			return fail()
		}
		ids = append(ids, m)
	}
	sources, e := mountSources(ids...)
	if e != nil {
		return fail()
	}
	absolute := func(f *os.File) (string, error) { return os.Readlink(anchorDir(f)) }
	p, e := absolute(d)
	if e != nil {
		return fail()
	}
	for i, r := range roots {
		q, e := absolute(r)
		if e != nil || pathWithin(p, q) || pathWithin(q, p) {
			return fail()
		}
		a, b := sources[id], sources[ids[i+1]]
		if a.device == b.device { // physical paths within underlying mount
			// mount root plus relative path from the mount point is resolved below
			pa, e := mountPhysicalPath(id, p)
			pb, e2 := mountPhysicalPath(ids[i+1], q)
			if e != nil || e2 != nil || pathWithin(pa, pb) || pathWithin(pb, pa) {
				return fail()
			}
		}
	}
	return d, nil
}
func mountPhysicalPath(id uint64, path string) (string, error) {
	data, e := os.ReadFile("/proc/self/mountinfo")
	if e != nil || len(data) > 2<<20 {
		return "", errUnsafePath
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		v, _ := strconv.ParseUint(fields[0], 10, 64)
		if v != id {
			continue
		}
		unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
		root, point := unescape.Replace(fields[3]), unescape.Replace(fields[4])
		if !pathWithin(point, path) {
			return "", errUnsafePath
		}
		rel, e := filepath.Rel(point, path)
		if e != nil {
			return "", e
		}
		return filepath.Join(root, rel), nil
	}
	return "", errUnsafePath
}
func readBackup(ctx context.Context, d *os.File) (backupManifest, error) {
	return readBackupMode(ctx, d, nil)
}

func readBackupMode(ctx context.Context, d *os.File, remap *restoreRemap) (m backupManifest, result error) {
	m, digest, e := readBackupManifest(ctx, d)
	if e != nil {
		return m, e
	}
	defer func() {
		if result != nil {
			m.close()
		}
	}()
	if e = m.verifyLocalEvidence(ctx); e != nil {
		return m, e
	}
	if e = m.verifyBootstrapEvidence(ctx); e != nil {
		return m, e
	}
	var transport inventoryMapping
	if remap != nil {
		remap.source, e = manifestSourcePermissions(m)
		if e != nil {
			return m, e
		}
		transport = remap.transport
	}
	for _, name := range []string{"config", "media"} {
		child, e := openChildDir(d, name)
		if e != nil {
			return m, e
		}
		if remap != nil && !ownedPrivateDir(child) {
			child.Close()
			return m, errUnsafePath
		}
		got, e := inventoryTree(withArchivedNames(ctx, "backup/"+name, nil), child)
		child.Close()
		if e != nil {
			return m, e
		}
		same := samePortableInventoryMapped(ctx, m.Trees[name], got, transport)
		got.close()
		if !same {
			return m, errCatalogue
		}
	}
	again, e := currentManifestDigest(ctx, d)
	if e != nil || again != digest {
		return m, errCatalogue
	}
	return m, nil
}
func inventoryReservation(inv treeInventory) (int64, error) {
	var total int64 = 64 << 20
	e := inv.each(context.Background(), false, func(v inventoryEntry) error {
		var e error
		total, e = checkedArchiveBytes(total, v.Size, 8192)
		return e
	})
	return total, e
}

type backupContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r backupContextReader) Read(p []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.r.Read(p)
}

type boundedCounter struct{ n, limit int64 }

func (w *boundedCounter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-w.n {
		return 0, errBudget
	}
	w.n += int64(len(p))
	return len(p), nil
}
func verifyLogicalEvidence(ctx context.Context, d *os.File, expected string) (int64, error) {
	f, e := openRegularAt(d, logicalExportName, unix.O_RDONLY, 0)
	if e != nil {
		return 0, e
	}
	defer f.Close()
	if !privateRegular(f) {
		return 0, errUnsafePath
	}
	st, e := f.Stat()
	if e != nil || st.Size() <= 0 {
		return 0, errBudget
	}
	h := sha256.New()
	n, e := io.Copy(h, backupContextReader{ctx, io.NewSectionReader(f, 0, st.Size())})
	after, statErr := f.Stat()
	if e != nil || statErr != nil || after.Size() != st.Size() || after.ModTime() != st.ModTime() || ctx.Err() != nil || n != st.Size() || fmt.Sprintf("%x", h.Sum(nil)) != expected {
		return 0, errCatalogue
	}
	return n, nil
}

// External credentials are never copied implicitly. References inside the
// original private config tree are mapped to its verified backup/restore copy.
// Validate bounded exact contents, including TLS key permissions, before use.
func referenceDigest(path string, secret bool) (string, error) {
	d, e := openAbsoluteDir(filepath.Dir(path))
	if e != nil {
		return "", errManagementConfig
	}
	defer d.Close()
	f, e := openRegularAt(d, filepath.Base(path), unix.O_RDONLY, 0)
	if e != nil {
		return "", errManagementConfig
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || secret && st.Mode().Perm()&0077 != 0 {
		return "", errManagementConfig
	}
	data, e := readBounded(f, 1<<20)
	if e != nil {
		return "", errManagementConfig
	}
	return catalogueDigest(data), nil
}

func preflightBackupConfigMode(ctx context.Context, d *os.File, cfg Config, m backupManifest, remap *restoreRemap) (settingsRecord, int64, archivePermissions, error) {
	var s settingsRecord
	var permissions archivePermissions
	n, e := verifyLogicalEvidence(ctx, d, m.LogicalSHA256)
	if e != nil {
		return s, 0, permissions, e
	}
	c, e := openChildDir(d, "config")
	if e != nil {
		return s, 0, permissions, e
	}
	defer c.Close()
	if pathExistsAt(c, catalogueName+"-journal") || pathExistsAt(c, catalogueName+"-wal") || pathExistsAt(c, catalogueName+"-shm") || restorePending(c) {
		return s, 0, permissions, errCatalogue
	}
	// Open only the verified backup database read-only with no recovery
	// journal permitted. A coherent backup must match its logical export.
	f, e := openRegularAt(c, catalogueName, unix.O_RDONLY, 0)
	if e != nil {
		return s, 0, permissions, e
	}
	defer f.Close()
	if !privateRegular(f) || !catalogueHeaderOK(f) {
		return s, 0, permissions, errCatalogue
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(anchorDir(c), catalogueName), RawQuery: "mode=ro&immutable=1"}
	db, e := sql.Open("sqlite", u.String())
	if e != nil {
		return s, 0, permissions, errCatalogue
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if e = validateCatalogueQuery(ctx, db, m.ArchiveID, false, true); e != nil {
		return s, 0, permissions, e
	}
	permissions, e = readArchivePermissionRecord(ctx, db)
	if e != nil {
		return s, 0, permissions, e
	}
	if remap == nil {
		if permissions.checkRequested(cfg) != nil {
			return s, 0, permissions, errUnsafePath
		}
	} else {
		if permissions != remap.source {
			return s, 0, permissions, errUnsafePath
		}
		if e = verifyCompanionInventoryQuery(ctx, db, m.Trees["media"], permissions); e != nil {
			return s, 0, permissions, e
		}
		permissions = remap.target
	}
	h := sha256.New()
	counter := &boundedCounter{limit: n}
	if e = exportLogicalQuery(ctx, db, io.MultiWriter(h, counter)); e != nil || counter.n != n || fmt.Sprintf("%x", h.Sum(nil)) != m.LogicalSHA256 {
		return s, 0, permissions, errCatalogue
	}
	// Validate the independently stored media binding before target creation.
	media, e := openChildDir(d, "media")
	if e != nil {
		return s, 0, permissions, e
	}
	defer media.Close()
	if e = checkPrivateNamespace(ctx, media); e != nil {
		return s, 0, permissions, e
	}
	private, e := openChildDir(media, archivePrivate)
	if e != nil {
		return s, 0, permissions, e
	}
	defer private.Close()
	id, e := readArchiveID(private)
	if e != nil || id != m.ArchiveID {
		return s, 0, permissions, errCatalogue
	}

	s, e = readBackupLocalSettings(ctx, c, m.ArchiveID)
	if e != nil {
		return s, 0, permissions, e
	}
	root, e := os.Readlink(anchorDir(c))
	if e != nil {
		return s, 0, permissions, e
	}
	e = preflightDestinationBootstrap(ctx, cfg, root)
	if e == nil && remap != nil {
		e = remap.plan(ctx, db, m)
	}
	return s, n, permissions, e
}

func backupArchiveCore(ctx context.Context, cfg Config, dir string, requireMount bool, healthPath string) error {
	var d *os.File
	var bootstrap bootstrapEvidence
	r, e := acquireAdmittedRoots(ctx, cfg, requireMount, false, false, func(r *archiveRoots, _ Config, _ settingsRecord) error {
		var err error
		d, err = externalRoot(dir, r.config, r.media)
		if err != nil {
			return err
		}
		if !emptyDir(d) {
			return errOccupied
		}
		warnBackupDrive(d)
		bootstrap, err = collectBootstrapEvidence(r)
		if err != nil {
			return err
		}
		return r.catalogue.fullIntegrity(ctx)
	})
	if d != nil {
		defer d.Close()
	}
	if e != nil {
		return e
	}
	defer r.Close()
	m := backupManifest{Version: backupBundleVersion, Kind: "v4", ArchiveID: r.id, Trees: map[string]treeInventory{}, ConfigRoot: cfg.ConfigDir, Bootstrap: bootstrap}
	defer m.close()
	cfg = r.configuration
	if _, e = r.settings.read(ctx); e != nil {
		return e
	}
	if e = r.settings.Close(); e != nil {
		return e
	}
	r.settings = nil
	if !settingsJournalSafe(r.config, true) {
		return errLocalSettings
	}
	// Measure exact export length before opening any destination file. Locks
	// prevent a writer from changing the catalogue or either inventory.
	count := &boundedCounter{limit: math.MaxInt64}
	h := sha256.New()
	if e = exportLogical(ctx, r.catalogue, io.MultiWriter(count, h)); e != nil {
		return e
	}
	m.LogicalSHA256 = fmt.Sprintf("%x", h.Sum(nil))
	for name, root := range map[string]*os.File{"config": r.config, "media": r.media} {
		inv, e := inventoryTree(withArchivedNames(ctx, name, r.catalogue), root)
		if e != nil {
			return e
		}
		m.Trees[name] = inv
	}
	if e = verifyAbsentDirectoryReferences(ctx, cfg, m.Trees); e != nil {
		return e
	}
	entry, ok, e := m.Trees["config"].entry(ctx, settingsName)
	if e != nil || !ok {
		return errLocalSettings
	}
	m.LocalSettings = settingsBackupEvidence{Version: settingsVersion, Schema: settingsSchemaFingerprint, SHA256: entry.SHA256}
	if e = m.verifyLocalEvidence(ctx); e != nil {
		return e
	}
	if e = m.verifyBootstrapEvidence(ctx); e != nil {
		return e
	}
	if e = verifyCompanionInventory(ctx, r.catalogue, m.Trees["media"]); e != nil {
		return e
	}
	var coverage map[string]backupHealthCounts
	var healthErr error
	if healthPath != "" {
		coverage, healthErr = backupHealthCoverage(ctx, r, m.Trees["media"])
		if healthErr != nil {
			return healthErr
		}
	}
	a, e := inventoryReservation(m.Trees["config"])
	if e != nil {
		return e
	}
	b, e := inventoryReservation(m.Trees["media"])
	if e != nil {
		return e
	}
	manifestCount := &boundedCounter{limit: math.MaxInt64}
	if e = writeBackupManifest(ctx, manifestCount, m); e != nil {
		return e
	}
	need, e := checkedArchiveBytes(a, b, count.n, manifestCount.n, 8192)
	if e != nil {
		return e
	}
	release, e := reserveSharedDisk(d, need)
	if e != nil {
		return e
	}
	defer release()
	h.Reset()
	out := &boundedCounter{limit: count.n}
	if e = privateOutput(d, logicalExportName, func(w io.Writer) error { return exportLogical(ctx, r.catalogue, io.MultiWriter(out, h, w)) }); e != nil || out.n != count.n || fmt.Sprintf("%x", h.Sum(nil)) != m.LogicalSHA256 {
		return errCatalogue
	}
	if e = r.catalogue.Close(); e != nil {
		return e
	}
	r.catalogue = nil
	if pathExistsAt(r.config, catalogueName+"-journal") {
		return errCatalogue
	}
	for name, root := range map[string]*os.File{"config": r.config, "media": r.media} {
		inv := m.Trees[name]
		child, e := mkdirOwned(d, name)
		if e != nil {
			return e
		}
		e = copyInventoryTree(withArchivedNames(ctx, name, nil), root, child, inv, nil)
		if e == nil {
			var got treeInventory
			got, e = inventoryTree(withArchivedNames(ctx, "backup/"+name, nil), child)
			if e == nil {
				if !samePortableInventory(ctx, inv, got) {
					e = errCatalogue
				}
				got.close()
			}
		}
		ce := child.Close()
		if e != nil || ce != nil {
			return errors.Join(e, ce)
		}
	}
	// Revalidate externally provisioned references before writing the manifest.
	if current, err := collectBootstrapEvidence(r); err != nil || !reflect.DeepEqual(current, m.Bootstrap) {
		return errManagementConfig
	}

	if e = privateOutput(d, backupManifestName, func(w io.Writer) error { return writeBackupManifest(ctx, w, m) }); e != nil {
		return e
	}
	if healthPath == "" {
		return nil
	}
	if healthErr != nil {
		return backupHealthReportError(healthErr)
	}
	manifestDigest, e := backupManifestSHA256(ctx, d)
	if e != nil {
		return backupHealthReportError(e)
	}
	report := backupHealthReport{
		Format: "backup-health/v1", ArchiveID: r.id, BundleVersion: backupBundleVersion,
		BundleManifestSHA256: manifestDigest, LogicalSHA256: m.LogicalSHA256,
		GeneratedAt: time.Now().UTC(), CopyResult: "verified", BaselineCoverage: coverage,
	}
	if e = writeBackupHealthReport(healthPath, report, r.config, r.media); e != nil {
		return backupHealthReportError(e)
	}
	return nil
}

// Admission covers the entire restore before either target is modified.
// Account for allocated copies plus the largest later transaction's working
// space. For logical restore the original database is not copied: bound the
// new database by max_page_count and allow a full journal plus growth room.
func restoreSpaceBudget(m backupManifest, logicalBytes int64, logical bool) (config, media, rebuildLimit int64, err error) {
	inv := m.Trees["config"]
	entry, ok, e := inv.entry(context.Background(), catalogueName)
	if e != nil || !ok || entry.Kind != "file" || entry.Size <= 0 || logicalBytes <= 0 {
		return 0, 0, 0, errBudget
	}
	dbSize := entry.Size
	if logical {
		inv = inv.without(catalogueName)
	}
	config, err = inventoryReservation(inv)
	if err != nil {
		return
	}
	media, err = inventoryReservation(m.Trees["media"])
	if err != nil {
		return
	}
	if logical {
		rebuildLimit, err = checkedArchiveBytes(logicalBytes, logicalBytes, logicalBytes, logicalBytes, 64<<20)
		if err != nil {
			return 0, 0, 0, err
		}
		// At peak a rebuilt DB and its full DELETE journal coexist. The
		// catalogue writer reserves the journal separately after copy release.
		config, err = checkedArchiveBytes(config, rebuildLimit, rebuildLimit, 64<<20)
	} else {
		config, err = checkedArchiveBytes(config, dbSize, 64<<20)
	}
	return
}

type archiveRestoreOptions struct {
	requireMount       bool // require distinct qualified mount roots
	logical            bool // rebuild the catalogue from verified logical evidence
	remapPermissions   bool // explicitly remap ownership and permission profile
	reuseLocalSettings bool // explicitly reuse verified source local settings
}

func restoreArchiveWithOptions(ctx context.Context, cfg Config, dir string, options archiveRestoreOptions, fault acquisitionFault) error {
	return restoreArchiveWithTransition(ctx, cfg, dir, options, fault, upgradeLockedCatalogue)
}

// The transition is executable-owned. Tests can exercise a synthetic successor
// without registering a fictitious production schema or accepting backup SQL.
func restoreArchiveWithTransition(ctx context.Context, cfg Config, dir string, options archiveRestoreOptions, fault acquisitionFault, transition func(context.Context, *archiveRoots) error) error {
	if transition == nil || options.remapPermissions && options.reuseLocalSettings {
		return errUpgradeSchema
	}
	var remap *restoreRemap
	if options.remapPermissions {
		if cfg.MediaPermissionProfile == "" {
			return errManagementConfig
		}
		p, e := requestedArchivePermissions(cfg)
		if e != nil {
			return e
		}
		remap = &restoreRemap{target: p}
		defer remap.close()
	}
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, options.requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	d, e := externalRoot(dir, r.config, r.media)
	if e != nil {
		return e
	}
	defer d.Close()
	cfg, e = destinationRestorePreferences(ctx, cfg, d, options.reuseLocalSettings)
	if e != nil {
		return e
	}
	m, e := readBackupMode(ctx, d, remap)
	if e != nil {
		return e
	}
	defer m.close()
	if !emptyDir(r.config) || !emptyDir(r.media) {
		return errOccupied
	}
	settings, logicalBytes, permissions, e := preflightBackupConfigMode(ctx, d, cfg, m, remap)
	if e != nil {
		return e
	}
	if options.reuseLocalSettings {
		_, effective, err := resolveLocalPreferences(settings.saved, cfg.preferenceOverrides)
		if err != nil || effective != cfg.activePreferences {
			return errLocalSettings
		}
	}
	if !permissions.directory(r.media) {
		return errUnsafePath
	}
	r.permissions = permissions
	a, b, rebuildLimit, e := restoreSpaceBudget(m, logicalBytes, options.logical)
	if e != nil {
		return e
	}
	releaseConfig, e := reserveSharedDisk(r.config, a)
	if e != nil {
		return e
	}
	defer releaseConfig()
	releaseMedia, e := reserveSharedDisk(r.media, b)
	if e != nil {
		return e
	}
	defer releaseMedia()
	// Acquire the exclusive new config lock before creating a pending marker.
	// A competing initializer must not acquire a marker in its own archive.
	r.configLock, e = takeStableArchiveLock(r.config, true)
	if e != nil {
		return e
	}
	if e = privateOutput(r.config, restoreMarker, func(w io.Writer) error { _, e := io.WriteString(w, m.ArchiveID); return e }); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "restore-marker"); e != nil {
		return e
	}
	r.private, e = mkdirOwned(r.media, archivePrivate)
	if e != nil {
		return e
	}
	r.mediaLock, e = takeStableArchiveLock(r.private, true)
	if e != nil {
		return e
	}
	for name, root := range map[string]*os.File{"config": r.config, "media": r.media} {
		src, e := openChildDir(d, name)
		if e != nil {
			return e
		}
		inBackup := withArchivedNames(ctx, "backup/"+name, nil)
		inv, e := inventoryTree(inBackup, src)
		want := m.Trees[name]
		var transport, destination inventoryMapping
		if remap != nil {
			transport = remap.transport
			want = remap.trees[name]
			destination = func(v inventoryEntry) (inventoryEntry, error) {
				mapped, ok, e := want.entry(ctx, v.Path)
				if e != nil || !ok {
					return v, errCatalogue
				}
				return mapped, nil
			}
		}
		if e == nil && !samePortableInventoryMapped(ctx, m.Trees[name], inv, transport) {
			e = errCatalogue
		}
		if options.logical && name == "config" {
			inv = inv.without(catalogueName)
		}
		if name == "config" && !options.reuseLocalSettings {
			inv = inv.without(settingsName)
		}
		if e == nil {
			e = copyInventoryTreeMapped(inBackup, src, root, inv, map[string]bool{archiveLock: true, archivePrivate: true, archivePrivate + "/" + archiveLock: true}, destination)
		}
		inv.close()
		src.Close()
		if e != nil {
			return e
		}
		got, e := inventoryTree(withArchivedNames(ctx, name, nil), root)
		if e != nil {
			return e
		}
		if name == "config" {
			got = got.without(restoreMarker)
		}
		if options.logical && name == "config" {
			want = want.without(catalogueName)
		}
		if name == "config" && !options.reuseLocalSettings {
			want = want.without(settingsName)
		}
		same := samePortableInventory(ctx, want, got)
		got.close()
		if !same {
			return errCatalogue
		}
		if e = tripAcquisition(fault, "restore-copy-"+name); e != nil {
			return e
		}
	}
	id, e := readArchiveID(r.private)
	if e != nil || id != m.ArchiveID {
		return errCatalogue
	}
	r.id = id
	// Retain the copied private directories independently of their names
	// so final admission can recheck their identities without relocking.
	if e = r.openPrivateWorkDirs(); e != nil {
		return e
	}
	// Copy reservations cover allocations now reflected in free space. The
	// catalogue wrapper separately reserves its journal/write growth.
	releaseConfig()
	releaseMedia()
	if options.reuseLocalSettings {
		r.settings, e = openSettingsStore(ctx, r.config, id, false)
	} else {
		r.settings, e = initSettingsStore(ctx, r.config, id)
	}
	if e != nil {
		return e
	}
	if e = r.resolveSettings(ctx, cfg, false); e != nil {
		return e
	}
	if options.logical {
		rebuildRelease, e := reserveSharedDisk(r.config, rebuildLimit)
		if e != nil {
			return e
		}
		defer rebuildRelease()
		// Preflight has already matched the logical export against the verified
		// backup DB. Only the supported canonical schema is admitted.
		f, e := openRegularAt(d, logicalExportName, unix.O_RDONLY, 0)
		if e != nil {
			return e
		}
		header, he := bufio.NewReaderSize(f, 4096).ReadSlice('\n')
		var rec logicalRecord
		if he != nil || strictJSONDocument(header, &rec) != nil || validateLogicalHeader(ctx, rec) != nil {
			f.Close()
			return errCatalogue
		}
		if _, e = f.Seek(0, io.SeekStart); e != nil {
			f.Close()
			return e
		}
		r.catalogue, e = initCatalogueVersion(ctx, r.config, id, r.permissions, rec.SchemaVersion)
		if e != nil {
			f.Close()
			return e
		}
		e = importLogicalBounded(ctx, r.catalogue, io.LimitReader(f, logicalBytes+1), rebuildLimit)
		ce := f.Close()
		if e != nil || ce != nil {
			return errors.Join(e, ce)
		}
		rebuildRelease()
	} else {
		r.catalogue, e = openCatalogue(ctx, r.config, id, false)
		if e != nil {
			return e
		}
	}
	if e = r.catalogue.validate(ctx, false); e != nil {
		return e
	}
	if e = r.catalogue.fullIntegrity(ctx); e != nil {
		return e
	}
	if remap == nil {
		if e = verifyCompanionInventory(ctx, r.catalogue, m.Trees["media"]); e != nil {
			return e
		}
	}
	h := sha256.New()
	if e = exportLogical(ctx, r.catalogue, h); e != nil || fmt.Sprintf("%x", h.Sum(nil)) != m.LogicalSHA256 {
		return errCatalogue
	}
	verifiedSize, e := verifyLogicalEvidence(ctx, d, m.LogicalSHA256)
	if e != nil || verifiedSize != logicalBytes {
		return errCatalogue
	}

	if remap != nil {
		if e = remap.bindDestination(ctx, r); e != nil {
			return e
		}
	}
	if e = r.loadPermissions(ctx); e != nil {
		return e
	}
	if e = sealRestoredCatalogue(ctx, r.catalogue, false); e != nil {
		return e
	}
	if e = r.permissions.checkRequested(cfg); e != nil {
		return e
	}
	if e = validateExternalBootstrap(r.configuration); e != nil {
		return e
	}
	// Seal copied identities and review-required credentials in the admitted
	// source schema before transitioning. Do not execute source-version SQL
	// against a successor schema. The pending marker and both locks remain.
	if e = transition(ctx, r); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "restore-validated"); e != nil {
		return e
	}
	if e = verifyRestoreDestination(ctx, r, cfg, options.requireMount); e != nil {
		return e
	}
	return endRestore(r.config)
}

// errRestoreUnsynced: everything is restored and can be started, but after a
// power failure the mark of an unfinished restore could be back.
var errRestoreUnsynced = errors.New("the end of the restore may not be stored")

func endRestore(config *os.File) error {
	if e := unix.Unlinkat(int(config.Fd()), restoreMarker, 0); e != nil {
		return e
	}
	if e := syncFolder(config); e != nil {
		return errors.Join(errRestoreUnsynced, e)
	}
	return nil
}

// Final admission is shared by full and catalogue-only restores. The paths
// must still name the qualified mount objects under the retained writer
// locks, not merely a directory that remains accessible through an old fd.
func verifyRestoreDestination(ctx context.Context, r *archiveRoots, cfg Config, requireMount bool) error {
	current, err := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if err != nil {
		return err
	}
	defer current.Close()
	for _, pair := range [][2]*os.File{{r.config, current.config}, {r.media, current.media}} {
		a, err := directoryIdentity(pair[0])
		b, otherErr := directoryIdentity(pair[1])
		if err != nil || otherErr != nil || a != b {
			return errUnsafePath
		}
	}
	if !archiveReady(ctx, r) || r.settings == nil || r.settings.checkFile() != nil {
		return errCatalogue
	}
	return nil
}

// BackupArchiveWithResult separates a complete faithful bundle copy from a
// failure to write its optional private acquisition-health report.
func BackupArchiveWithResult(cfg Config, dir string) (bool, error) {
	return backupArchiveWithResult(context.Background(), cfg, dir, true)
}

func backupArchiveWithResult(ctx context.Context, cfg Config, dir string, requireMount bool) (bool, error) {
	reportPath, err := filepath.Abs(dir + ".health.json")
	if err != nil {
		return false, errBackupHealthReport
	}
	err = backupArchiveCore(ctx, cfg, dir, requireMount, reportPath)
	if errors.Is(err, errBackupHealthReport) {
		return true, err
	}
	return err == nil, err
}
func RestoreArchive(cfg Config, dir string) error {
	return restoreArchiveWithOptions(context.Background(), cfg, dir, archiveRestoreOptions{requireMount: true}, nil)
}

func RestoreArchiveReuseLocalSettings(cfg Config, dir string, logical bool) error {
	return restoreArchiveWithOptions(context.Background(), cfg, dir, archiveRestoreOptions{requireMount: true, logical: logical, reuseLocalSettings: true}, nil)
}

func RestoreLogicalArchive(cfg Config, dir string) error {
	return restoreArchiveWithOptions(context.Background(), cfg, dir, archiveRestoreOptions{requireMount: true, logical: true}, nil)
}

// Both full and catalogue-only restores disable stale distribution authority.
// Catalogue-only recovery also pauses acquisition until operator review.
func sealRestoredCatalogue(ctx context.Context, c *catalogue, pause bool) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if e := sealInterruptedMediaProtection(ctx, tx, true); e != nil {
			return e
		}
		// A restored schedule cannot assert current ownership of its old backup
		// destination or an active attempt. Preserve the selected policy, but
		// require explicit re-enablement on the restored installation.
		_, e := tx.ExecContext(ctx, `UPDATE catalogue_backup_policy SET enabled=0,next_due=NULL,last_attempt=NULL,last_success=NULL,result='never',scheduled_result='never'; UPDATE archive SET network_review_required=1 WHERE EXISTS(SELECT 1 FROM trusted_network_rules); UPDATE intents SET held_reason='restored-identity-unverified' WHERE held_reason IS NOT 'restored-identity-unverified'`)
		if e == nil {
			// A copied physical identity cannot be revalidated as an ordinary
			// operational hold, even if it was already held before backup.
			_, e = tx.ExecContext(ctx, `UPDATE deletion_intents SET held_reason='restored-identity-unverified' WHERE held_reason IS NOT 'restored-identity-unverified'`)
		}
		if e == nil {
			_, e = tx.ExecContext(ctx, `UPDATE artwork_intents SET restored=1;UPDATE protected_promotions SET restored=1;DELETE FROM rss_podcasts;DELETE FROM rss_global`)
			if e == nil {
				// A copied snapshot may predate a later revocation. Keep only the
				// verifier and require explicit individual review after restore.
				_, e = tx.ExecContext(ctx, `UPDATE rss_grants SET restore_pending=1`)
			}
		}
		if e == nil {
			_, e = tx.ExecContext(ctx, `UPDATE companion_file_intents SET restored=1`)
		}
		if e == nil {
			// A copied archive never inherits a pending approval token.
			_, e = tx.ExecContext(ctx, `DELETE FROM companion_blob_repair_previews; UPDATE companion_file_repairs SET restored=1`)
		}
		if e == nil {
			e = sealRestoredNotifications(ctx, tx)
		}
		if e == nil && pause {
			_, e = tx.ExecContext(ctx, `UPDATE podcasts SET paused=1`)
		}
		return e
	})
}
