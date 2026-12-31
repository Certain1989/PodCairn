package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

var errBackupHealthReport = errors.New("backup copy verified; private health report unavailable")

type backupHealthCounts struct {
	Expected int `json:"expected"`
	Matched  int `json:"baseline_match"`
	Missing  int `json:"missing"`
	Mismatch int `json:"mismatch"`
	Unknown  int `json:"unknown_or_unbaselined"`
}

// backupHealthReport is a private companion record, not part of the sealed
// bundle and not authority to restore or classify media as codec-valid.
type backupHealthReport struct {
	Format               string                        `json:"format"`
	ArchiveID            string                        `json:"archive_id"`
	BundleVersion        int                           `json:"bundle_version"`
	BundleManifestSHA256 string                        `json:"bundle_manifest_sha256"`
	LogicalSHA256        string                        `json:"logical_sha256"`
	GeneratedAt          time.Time                     `json:"generated_at"`
	CopyResult           string                        `json:"copy_result"`
	BaselineCoverage     map[string]backupHealthCounts `json:"baseline_coverage"`
}

func backupHealthCoverage(ctx context.Context, r *archiveRoots, inv treeInventory) (map[string]backupHealthCounts, error) {
	coverage := map[string]backupHealthCounts{
		"audio": {}, "protected_originals": {}, "file_companions": {}, "inline_companions": {}, "covers": {},
	}
	count := func(class, relative, hash string, size sql.NullInt64, protected bool) error {
		v := coverage[class]
		v.Expected++
		if relative == "" || hash == "" || !size.Valid || size.Int64 < 0 {
			v.Unknown++
			coverage[class] = v
			return nil
		}
		got, ok, err := inv.entry(ctx, relative)
		if err != nil {
			return err
		}
		if !ok {
			v.Missing++
		} else {
			wantMode := r.permissions.fileMode(protected)
			if got.Kind != "file" || got.Size != size.Int64 || got.SHA256 != hash || got.UID != r.permissions.uid || got.GID != r.permissions.gid || got.Mode != wantMode || got.Alias != "" || got.Links != 1 {
				v.Mismatch++
			} else {
				v.Matched++
			}
		}
		coverage[class] = v
		return nil
	}
	if err := r.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT p.folder_name,p.podcast_id,coalesce(n.exact_name,''),e.final_size,e.final_sha256,
EXISTS(SELECT 1 FROM protected_originals o WHERE o.episode_id=e.episode_id)
FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id
LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned'
WHERE e.phase='archived' ORDER BY e.episode_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var folder, podcast, name, hash string
			var size sql.NullInt64
			var protected bool
			if err = rows.Scan(&folder, &podcast, &name, &size, &hash, &protected); err != nil {
				rows.Close()
				return err
			}
			class := "audio"
			relative := ""
			if validPodcastFolder(folder) && validRootBinding(podcast) && visibleComponent(name) {
				if protected {
					class = "protected_originals"
					relative = archivePrivate + "/" + protectedFolder(podcast) + "/" + name
				} else {
					relative = folder + "/" + name
				}
			}
			if err = count(class, relative, hash, size, protected); err != nil {
				rows.Close()
				return err
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}

		rows, err = c.QueryContext(ctx, `SELECT p.folder_name,a.podcast_id,a.size,a.sha256 FROM artwork_evidence a JOIN podcasts p ON p.podcast_id=a.podcast_id ORDER BY a.podcast_id,a.claim_key`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var folder, podcast, hash string
			var size sql.NullInt64
			if err = rows.Scan(&folder, &podcast, &size, &hash); err != nil {
				rows.Close()
				return err
			}
			relative := ""
			if validPodcastFolder(folder) && validRootBinding(podcast) {
				relative = folder + "/" + coverFilename
			}
			if err = count("covers", relative, hash, size, false); err != nil {
				rows.Close()
				return err
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		return rows.Close()
	}); err != nil {
		return nil, err
	}

	// Inventory readback has already hashed file-backed companions. Report the
	// observed baseline result separately while preserving the strict admission
	// gate used by the bundle copy.
	if err := r.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id,f.size,a.sha256,coalesce(d.phase,x.phase,'')
FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id
LEFT JOIN deletion_files d ON d.podcast_id=a.podcast_id AND d.exact_name='companion-'||a.asset_id||'.asset' LEFT JOIN companion_removals x ON x.asset_id=a.asset_id
ORDER BY a.asset_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var podcast, asset, hash, phase string
			var size sql.NullInt64
			if err = rows.Scan(&podcast, &asset, &size, &hash, &phase); err != nil {
				rows.Close()
				return err
			}
			path := archivePrivate + "/" + protectedFolder(podcast) + "/" + companionFilename(asset)
			counts := coverage["file_companions"]
			if (phase == "removed" || phase == "unlinking") && size.Valid {
				if _, present, e := inv.entry(ctx, path); e == nil && !present {
					continue
				}
			}
			counts.Expected++
			entry, present, e := inv.entry(ctx, path)
			if e != nil {
				rows.Close()
				return e
			}
			if !present {
				counts.Missing++
			} else if !size.Valid || entry.Kind != "file" || entry.Size != size.Int64 || entry.SHA256 != hash || entry.Mode != privateFileMode || entry.UID != r.permissions.uid || entry.GID != r.permissions.gid || entry.Alias != "" || entry.Links != 1 {
				counts.Mismatch++
			} else {
				counts.Matched++
			}
			coverage["file_companions"] = counts
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		return rows.Close()
	}); err != nil {
		return nil, err
	}
	var inline int
	if err := r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT coalesce(sum(CASE WHEN a.state='retained' AND a.storage_kind='inline' THEN 1 ELSE 0 END),0) FROM companion_assets a`).Scan(&inline)
	}); err != nil {
		return nil, err
	}
	// The stopped full-integrity check already compared each inline body with
	// its canonical digest while the coherent catalogue was locked.
	coverage["inline_companions"] = backupHealthCounts{Expected: inline, Matched: inline}
	return coverage, nil
}

func writeBackupHealthReport(path string, value backupHealthReport, roots ...*os.File) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !visibleComponent(filepath.Base(path)) {
		return errBackupHealthReport
	}
	dir, err := externalRoot(filepath.Dir(path), roots...)
	if err != nil {
		return errBackupHealthReport
	}
	defer dir.Close()
	err = commandOutput(dir, filepath.Base(path), func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(true)
		if e := enc.Encode(value); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		return errors.Join(errBackupHealthReport, err)
	}
	return nil
}

func backupManifestSHA256(ctx context.Context, d *os.File) (string, error) {
	digest, err := currentManifestDigest(ctx, d)
	if err != nil || len(digest) != 64 {
		return "", errCatalogue
	}
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size {
		return "", errCatalogue
	}
	return digest, nil
}

// BackupReportDiagnostic is for a complete backup whose report failed.
func BackupReportDiagnostic(e error) string {
	return "the backup is complete and verified; " + commandOutputDiagnostic("its report", e)
}

func backupHealthReportError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errBackupHealthReport, err)
}
