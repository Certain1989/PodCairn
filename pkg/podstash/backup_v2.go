package podstash

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const backupManifestName = "manifest.json"
const logicalExportName = "catalogue.jsonl"
const restoreMarker = ".restore-pending"

type backupManifest struct {
	Version            int                      `json:"version"`
	Kind               string                   `json:"kind"`
	ArchiveID          string                   `json:"archive_id"`
	Trees              map[string]treeInventory `json:"trees"`
	LogicalSHA256      string                   `json:"logical_sha256,omitempty"`
	ExternalReferences []string                 `json:"external_references,omitempty"`
}

func privateOutput(dir *os.File, name string, write func(io.Writer) error) error {
	f, e := openRegularAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return e
	}
	e = write(f)
	return errors.Join(e, f.Sync(), f.Close(), dir.Sync())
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
func writeBackup(ctx context.Context, d *os.File, m backupManifest, roots map[string]*os.File) error {
	if !emptyDir(d) {
		return errOccupied
	}
	m.Trees = map[string]treeInventory{}
	for name, root := range roots {
		inv, e := inventoryTree(ctx, root)
		if e != nil {
			return e
		}
		child, e := mkdirOwned(d, name)
		if e != nil {
			return e
		}
		e = copyInventoryTree(ctx, root, child, inv, nil)
		if e == nil {
			var restored treeInventory
			restored, e = inventoryTree(ctx, child)
			if e == nil && !samePortableInventory(inv, restored) {
				e = errCatalogue
			}
		}
		ce := child.Close()
		if e != nil || ce != nil {
			return errors.Join(e, ce)
		}
		m.Trees[name] = inv
	}
	return privateOutput(d, backupManifestName, func(w io.Writer) error { return json.NewEncoder(w).Encode(m) })
}
func readBackup(ctx context.Context, d *os.File, kind string) (backupManifest, string, error) {
	var m backupManifest
	raw, e := privateInput(d, backupManifestName, 2*maxInventoryManifest)
	if e != nil {
		return m, "", e
	}
	if json.Unmarshal(raw, &m) != nil || m.Version != 1 || m.Kind != kind || !validRootBinding(m.ArchiveID) {
		return m, "", errCatalogue
	}
	names := []string{"legacy"}
	if kind == "v2" {
		names = []string{"config", "media"}
	}
	if len(m.Trees) != len(names) {
		return m, "", errCatalogue
	}
	for _, name := range names {
		want, ok := m.Trees[name]
		if !ok {
			return m, "", errCatalogue
		}
		child, e := openChildDir(d, name)
		if e != nil {
			return m, "", e
		}
		got, e := inventoryTree(ctx, child)
		child.Close()
		if e != nil || !samePortableInventory(want, got) {
			return m, "", errCatalogue
		}
	}
	return m, catalogueDigest(raw), nil
}
func backupLegacy(ctx context.Context, cfg Config, dir string, requireMount bool) error {
	r, e := acquireLegacyRoot(cfg.DataDir, requireMount, cfg.LegacyRootID)
	if e != nil {
		return e
	}
	defer r.Close()
	d, e := externalRoot(dir, r.dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return writeBackup(ctx, d, backupManifest{Version: 1, Kind: "legacy", ArchiveID: r.binding}, map[string]*os.File{"legacy": r.dir})
}
func restoreLegacy(ctx context.Context, dir, target string) error {
	d, e := externalRoot(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	m, _, e := readBackup(ctx, d, "legacy")
	if e != nil {
		return e
	}
	out, e := externalRoot(target, d)
	if e != nil {
		return e
	}
	defer out.Close()
	if !emptyDir(out) {
		return errOccupied
	}
	src, e := openChildDir(d, "legacy")
	if e != nil {
		return e
	}
	defer src.Close()
	inv, e := inventoryTree(ctx, src)
	if e != nil {
		return e
	}
	if e = copyInventoryTree(ctx, src, out, inv, nil); e != nil {
		return e
	}
	got, e := inventoryTree(ctx, out)
	if e != nil || !samePortableInventory(m.Trees["legacy"], got) {
		return errCatalogue
	}
	return nil
}
func backupArchive(ctx context.Context, cfg Config, dir string, requireMount bool) error {
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	d, e := externalRoot(dir, r.config, r.media)
	if e != nil {
		return e
	}
	defer d.Close()
	if !emptyDir(d) {
		return errOccupied
	}
	m := backupManifest{Version: 1, Kind: "v2", ArchiveID: r.id, Trees: map[string]treeInventory{}}
	settings, e := readArchiveConfig(r, cfg)
	if e != nil {
		return e
	}
	for _, p := range []string{settings.AuthHashFile, settings.TLSCertFile, settings.TLSKeyFile} {
		if p != "" && !pathWithin(cfg.ConfigDir, p) {
			m.ExternalReferences = append(m.ExternalReferences, p)
		}
	}
	h := sha256.New()
	if e = privateOutput(d, logicalExportName, func(w io.Writer) error { return exportLogical(ctx, r.catalogue, io.MultiWriter(h, w)) }); e != nil {
		return e
	}
	m.LogicalSHA256 = fmt.Sprintf("%x", h.Sum(nil))
	if e = r.catalogue.Close(); e != nil {
		return e
	}
	r.catalogue = nil
	if pathExistsAt(r.config, catalogueName+"-journal") {
		return errCatalogue
	}
	for name, root := range map[string]*os.File{"config": r.config, "media": r.media} {
		inv, e := inventoryTree(ctx, root)
		if e != nil {
			return e
		}
		child, e := mkdirOwned(d, name)
		if e != nil {
			return e
		}
		e = copyInventoryTree(ctx, root, child, inv, nil)
		if e == nil {
			var got treeInventory
			got, e = inventoryTree(ctx, child)
			if e == nil && !samePortableInventory(inv, got) {
				e = errCatalogue
			}
		}
		ce := child.Close()
		if e != nil || ce != nil {
			return errors.Join(e, ce)
		}
		m.Trees[name] = inv
	}
	return privateOutput(d, backupManifestName, func(w io.Writer) error { return json.NewEncoder(w).Encode(m) })
}
func restoreArchive(ctx context.Context, cfg Config, dir string, requireMount bool) error {
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	d, e := externalRoot(dir, r.config, r.media)
	if e != nil {
		return e
	}
	defer d.Close()
	m, _, e := readBackup(ctx, d, "v2")
	if e != nil {
		return e
	}
	if !emptyDir(r.config) || !emptyDir(r.media) {
		return errOccupied
	}
	if e = privateOutput(r.config, restoreMarker, func(w io.Writer) error { _, e := io.WriteString(w, m.ArchiveID); return e }); e != nil {
		return e
	}
	r.configLock, e = takeStableArchiveLock(r.config, true)
	if e != nil {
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
		inv, e := inventoryTree(ctx, src)
		if e == nil {
			e = copyInventoryTree(ctx, src, root, inv, map[string]bool{archiveLock: true, archivePrivate: true, archivePrivate + "/" + archiveLock: true})
		}
		src.Close()
		if e != nil {
			return e
		}
		got, e := inventoryTree(ctx, root)
		if e != nil {
			return e
		}
		if name == "config" {
			for i, v := range got.Entries {
				if v.Path == restoreMarker {
					got.Entries = append(got.Entries[:i], got.Entries[i+1:]...)
					break
				}
			}
		}
		if !samePortableInventory(m.Trees[name], got) {
			return errCatalogue
		}
	}
	id, e := readArchiveID(r.private)
	if e != nil || id != m.ArchiveID {
		return errCatalogue
	}
	r.id = id
	r.catalogue, e = openCatalogue(ctx, r.config, id, false)
	if e != nil {
		return e
	}
	h := sha256.New()
	if e = exportLogical(ctx, r.catalogue, h); e != nil || fmt.Sprintf("%x", h.Sum(nil)) != m.LogicalSHA256 {
		return errCatalogue
	}
	f, e := openRegularAt(d, logicalExportName, unix.O_RDONLY, 0)
	if e != nil {
		return e
	}
	h.Reset()
	_, e = io.Copy(h, io.LimitReader(f, maxInventoryBytes+1))
	ce := f.Close()
	if e != nil || ce != nil || fmt.Sprintf("%x", h.Sum(nil)) != m.LogicalSHA256 {
		return errCatalogue
	}
	// Physical identities cannot survive a copied restore. Keep all original
	// intents and claims, but require explicit reconciliation before mutation.
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE intents SET held_reason='restored-identity-unverified' WHERE held_reason IS NULL`)
		return e
	}); e != nil {
		return e
	}
	if e = unix.Unlinkat(int(r.config.Fd()), restoreMarker, 0); e != nil {
		return e
	}
	return r.config.Sync()
}
func BackupLegacy(cfg Config, dir string) error {
	return backupLegacy(context.Background(), cfg, dir, true)
}
func RestoreLegacy(dir, target string) error { return restoreLegacy(context.Background(), dir, target) }
func BackupArchive(cfg Config, dir string) error {
	return backupArchive(context.Background(), cfg, dir, true)
}
func RestoreArchive(cfg Config, dir string) error {
	return restoreArchive(context.Background(), cfg, dir, true)
}
