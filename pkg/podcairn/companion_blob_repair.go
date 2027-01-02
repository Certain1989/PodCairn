package podcairn

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The exact original's digest is the authority, never the latest publisher
// response. Small companion originals and the bounded private preview are
// SQLite BLOBs; confirmation changes the body, observation and history in
// one durable transaction, without a filesystem operation to reconcile.
type companionRepairReport struct {
	Asset         string `json:"companion"`
	Status        string `json:"status"`
	Storage       string `json:"storage,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Source        string `json:"source_kind,omitempty"`
	Expected      string `json:"expected_sha256,omitempty"`
	Observed      string `json:"observed_sha256,omitempty"`
	ObservedSize  int64  `json:"observed_size"`
	CandidateSize *int64 `json:"candidate_size,omitempty"`
	Transaction   string `json:"transaction,omitempty"`
	Token         string `json:"confirmation_token,omitempty"`
	Expires       string `json:"expires_at,omitempty"`
	Unreadable    bool   `json:"sets_unreadable_aside,omitempty"`
}
type companionRepairTarget struct {
	hash                         string
	body                         []byte
	generation, sourceGeneration int64
}

func validCompanionID(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// The token binds the preview to the original scope, damage, candidate and
// generations. Keep the serialized field order stable for persisted previews.
type companionBlobRepairProof struct {
	transaction, podcast, asset             string
	expected, observed, manifest, authority string
	expires, observedSize, candidateSize    int64
	generation, sourceGeneration            int64
}

func (p companionBlobRepairProof) tokenDigest(token string) string {
	b, _ := json.Marshal([]any{
		p.transaction, p.podcast, p.asset,
		p.expected, p.observed, p.manifest, p.authority,
		p.expires, p.observedSize, p.candidateSize,
		p.generation, p.sourceGeneration, token,
	})
	return catalogueDigest(b)
}

func readCompanionRepairTarget(ctx context.Context, q catalogueQuery, podcast, asset string) (companionRepairTarget, error) {
	var t companionRepairTarget
	// Keep file-backed originals out of this operation, and refuse a deletion
	// or a held archive. Never follow a locator or interpret the original.
	e := q.QueryRowContext(ctx, `SELECT a.sha256,a.body,p.generation,p.source_generation FROM companion_assets a JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.asset_id=? AND a.podcast_id=? AND a.state='retained' AND p.held_reason IS NULL AND a.storage_kind='inline' AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=a.podcast_id)`, asset, podcast).Scan(&t.hash, &t.body, &t.generation, &t.sourceGeneration)
	if e != nil || !validCompanionID(t.hash) || int64(len(t.body)) > maxInlineCompanionBytes {
		return t, errRepairHeld
	}
	return t, nil
}

// Read and verify the particular native backup database, not every unrelated
// media file in a possibly large archive. Its unique manifest entry, stable
// bytes, private ownership, archive binding and catalogue schema all must
// match. The exact candidate is verified separately against the live baseline.
func backupCompanionBlob(ctx context.Context, r *archiveRoots, podcast, asset, baseline, root string) ([]byte, string, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, "", errRepairHeld
	}
	b, e := externalRoot(root, r.config, r.media)
	if e != nil {
		return nil, "", errRepairHeld
	}
	defer b.Close()
	m, digest, e := readBackupManifest(ctx, b)
	if e != nil || m.ArchiveID != r.id {
		m.close()
		return nil, "", errRepairHeld
	}
	defer m.close()
	entry, ok, e := m.Trees["config"].entry(ctx, catalogueName)
	if e != nil || !ok || entry.Kind != "file" || entry.Alias != "" || entry.Links != 1 || entry.Size <= 0 || !validCompanionID(entry.SHA256) {
		return nil, "", errRepairHeld
	}
	want, size := entry.SHA256, entry.Size
	d, e := verificationOpen(b, "config", unix.O_DIRECTORY)
	if e != nil {
		return nil, "", errRepairHeld
	}
	defer d.Close()
	var st unix.Stat_t
	if unix.Fstatat(int(d.Fd()), catalogueName, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Size != size || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) || st.Mode&0777 != 0600 {
		return nil, "", errRepairHeld
	}
	got, e := hashInventoryFile(ctx, d, catalogueName, st, nil)
	if e != nil || got != want {
		return nil, "", errRepairHeld
	}
	c, e := openCatalogueMode(ctx, d, r.id, false, true)
	if e != nil {
		return nil, "", errRepairHeld
	}
	defer c.Close()

	var body []byte
	var hash string
	e = c.read(ctx, func(q *sql.Conn) error {
		filter := ""

		filter = " AND a.storage_kind='inline'"

		return q.QueryRowContext(ctx, `SELECT body,sha256 FROM companion_assets a WHERE asset_id=? AND podcast_id=? AND state='retained'`+filter, asset, podcast).Scan(&body, &hash)
	})
	if e != nil || int64(len(body)) > maxInlineCompanionBytes || hash != baseline || catalogueDigest(body) != baseline || c.checkFile() != nil {
		return nil, "", errRepairHeld
	}
	// Confirm that the file stayed the exact verified object through the SQL
	// read. Never use an altered backup database even if the row still matches.
	got, e = hashInventoryFile(ctx, d, catalogueName, st, nil)
	if e != nil || got != want {
		return nil, "", errRepairHeld
	}
	return body, digest, nil
}

func expireCompanionBlobPreviews(ctx context.Context, c *catalogue, now time.Time) error {

	when := now.UnixMilli()
	var exists bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_blob_repair_previews WHERE expires_at<=?)`, when).Scan(&exists)
	}); e != nil || !exists {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `DELETE FROM companion_blob_repair_previews WHERE expires_at<=?`, when)
		return e
	})
}

func runLocalCompanionRepair(ctx context.Context, r *archiveRoots, podcast string, req localRequest) (report companionRepairReport, result error) {
	report.Asset = req.Companion
	report.Mode = "damaged-exact"
	report.Source = "backup"
	if !validCompanionID(req.Companion) || req.RepairSource != "" && req.RepairSource != "backup" {
		return report, errSettings
	}
	if _, e := companionClaim(ctx, r.catalogue, podcast, req.Companion); e == nil {
		if e = validateLocalCompanionRepairShape(req, true); e != nil {
			return report, e
		}
		return runLocalCompanionFileRepair(ctx, r, podcast, req, qualifiedRepairExchange, nil)
	} else if !errors.Is(e, sql.ErrNoRows) {
		return report, e
	}
	if e := validateLocalCompanionRepairShape(req, false); e != nil {
		return report, e
	}

	unlock, ok := claimPodcast(ctx, podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	c := r.catalogue
	asset := req.Companion
	authority := localRepairAuthority()
	now := time.Now().UTC()
	switch req.Action {
	case "companion-repair-plan", "companion-repair-preview":
		var t companionRepairTarget
		e := c.read(ctx, func(q *sql.Conn) error {
			var e error
			t, e = readCompanionRepairTarget(ctx, q, podcast, asset)
			return e
		})
		if e != nil {
			return report, e
		}
		report.Storage = "catalogue"
		report.Expected = t.hash
		report.Observed = catalogueDigest(t.body)
		report.ObservedSize = int64(len(t.body))
		if report.Expected == report.Observed {
			report.Status = "already-exact"
			return report, nil
		}
		body, manifest, e := backupCompanionBlob(ctx, r, podcast, asset, t.hash, r.configuration.RepairBackupDir)
		if e != nil {
			report.Status = "exact-backup-unavailable"
			return report, e
		}
		size := int64(len(body))
		report.CandidateSize = &size
		report.Status = "exact-backup-available"
		if req.Action == "companion-repair-plan" {
			return report, nil
		}
		if e = expireCompanionBlobPreviews(ctx, c, now); e != nil {
			return report, e
		}
		txn, e := randomName("")
		if e != nil {
			return report, e
		}
		token, e := randomName("")
		if e != nil {
			return report, e
		}
		expires := time.Now().Add(repairPreviewLifetime).UnixMilli()
		e = c.write(ctx, func(tx *sql.Tx) error {
			current, e := readCompanionRepairTarget(ctx, tx, podcast, asset)
			if e != nil || current.hash != t.hash || current.generation != t.generation || current.sourceGeneration != t.sourceGeneration || catalogueDigest(current.body) != report.Observed || len(current.body) != len(t.body) {
				return errRepairHeld
			}
			count, total, e := companionRepairReservations(ctx, tx)
			if e != nil {
				return e
			}
			if count >= 2 || total > maxRepairReservationBytes-size {
				return errBudget
			}
			proof := companionBlobRepairProof{
				transaction: txn, podcast: podcast, asset: asset,
				expected: t.hash, observed: report.Observed, manifest: manifest, authority: authority,
				expires: expires, observedSize: report.ObservedSize, candidateSize: size,
				generation: t.generation, sourceGeneration: t.sourceGeneration,
			}
			return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_blob_repair_previews(txn_id,asset_id,podcast_id,generation,source_generation,expected_sha256,observed_sha256,observed_size,candidate,backup_manifest_sha256,authority,token_sha256,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				txn, asset, podcast, t.generation, t.sourceGeneration,
				t.hash, report.Observed, report.ObservedSize, body, manifest, authority,
				proof.tokenDigest(token), expires))
		})
		if e != nil {
			return report, e
		}
		report.Transaction = txn
		report.Token = token
		report.Expires = time.UnixMilli(expires).UTC().Format(time.RFC3339Nano)
		report.Status = "awaiting-confirmation"
		return report, nil
	case "companion-repair-confirm":
		if !req.Confirm || !validRootBinding(req.Transaction) || !validRootBinding(req.Token) {
			return report, errSettings
		}
		e := c.write(ctx, func(tx *sql.Tx) error {
			var expected, observed, manifest, token string
			var expires int64
			var candidate []byte
			var oldSize, generation, sourceGeneration int64
			if e := tx.QueryRowContext(ctx, `SELECT expected_sha256,observed_sha256,observed_size,candidate,backup_manifest_sha256,token_sha256,expires_at,generation,source_generation FROM companion_blob_repair_previews WHERE txn_id=? AND asset_id=? AND podcast_id=? AND authority=?`, req.Transaction, asset, podcast, authority).Scan(&expected, &observed, &oldSize, &candidate, &manifest, &token, &expires, &generation, &sourceGeneration); e != nil {
				return errRepairHeld
			}
			now = time.Now().UTC()
			proof := companionBlobRepairProof{
				transaction: req.Transaction, podcast: podcast, asset: asset,
				expected: expected, observed: observed, manifest: manifest, authority: authority,
				expires: expires, observedSize: oldSize, candidateSize: int64(len(candidate)),
				generation: generation, sourceGeneration: sourceGeneration,
			}
			if !repairExpiryValid(sql.NullInt64{Int64: expires, Valid: true}, now) || subtle.ConstantTimeCompare([]byte(token), []byte(proof.tokenDigest(req.Token))) != 1 || int64(len(candidate)) > maxInlineCompanionBytes || catalogueDigest(candidate) != expected {
				return errRepairHeld
			}
			t, e := readCompanionRepairTarget(ctx, tx, podcast, asset)
			if e != nil || t.hash != expected || t.generation != generation || t.sourceGeneration != sourceGeneration || int64(len(t.body)) != oldSize || catalogueDigest(t.body) != observed {
				return errRepairHeld
			}
			// Repair history and consumption of the confirmation token are committed
			// atomically with the exact body. A rollback leaves all evidence intact.
			if e = exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET body=? WHERE asset_id=? AND podcast_id=? AND sha256=? AND body=?`, candidate, asset, podcast, expected, t.body)); e != nil {
				return e
			}
			if e = exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_verifications(asset_id,baseline_sha256,observed_sha256,status,checked_at) VALUES(?,?,?,'verified',?) ON CONFLICT(asset_id) DO UPDATE SET baseline_sha256=excluded.baseline_sha256,observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, asset, expected, expected, now.UnixMilli())); e != nil {
				return e
			}
			if e = exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_blob_repair_history(txn_id,asset_id,expected_sha256,observed_sha256,observed_size,restored_size,backup_manifest_sha256,authority,repaired_at) VALUES(?,?,?,?,?,?,?,?,?)`, req.Transaction, asset, expected, observed, oldSize, len(candidate), manifest, authority, now.UnixMilli())); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_blob_repair_previews WHERE txn_id=?`, req.Transaction))
		})
		if e != nil {
			return report, e
		}
		report.Status = "restored"
		report.Transaction = req.Transaction
		return report, nil
	case "companion-repair-cancel":
		if !validRootBinding(req.Transaction) {
			return report, errSettings
		}
		e := c.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_blob_repair_previews WHERE txn_id=? AND asset_id=? AND podcast_id=? AND authority=?`, req.Transaction, asset, podcast, authority))
		})
		if e != nil {
			return report, e
		}
		report.Status = "cancelled"
		return report, nil
	}
	return report, errSettings
}

type companionListEntry struct {
	Asset             string `json:"companion"`
	Kind              string `json:"kind"`
	Storage           string `json:"storage"`
	Status            string `json:"verification"`
	Size              int64  `json:"size"`
	RepairTransaction string `json:"repair_transaction,omitempty"`
	RepairState       string `json:"repair_state,omitempty"`
}
type companionListPage struct {
	Rows []companionListEntry `json:"companions"`
	Next string               `json:"next,omitempty"`
}

func listRepairCompanions(ctx context.Context, c *catalogue, podcast, after string) (companionListPage, error) {
	out := companionListPage{Rows: []companionListEntry{}}
	if after != "" && !validCompanionID(after) {
		return out, errSettings
	}
	e := c.read(ctx, func(q *sql.Conn) error {
		extra := ",'', ''"
		joins := ""

		extra = `,coalesce(fr.txn_id,bp.txn_id,''),CASE WHEN fr.restored=1 THEN 'restored-identity-unverified' WHEN fr.held=1 THEN fr.phase||'-held' WHEN fr.txn_id IS NOT NULL THEN fr.phase WHEN bp.txn_id IS NOT NULL THEN 'preview' ELSE '' END`
		joins = ` LEFT JOIN companion_file_repairs fr ON fr.asset_id=a.asset_id LEFT JOIN companion_blob_repair_previews bp ON bp.asset_id=a.asset_id`

		rows, e := q.QueryContext(ctx, `SELECT a.asset_id,a.kind,CASE WHEN f.asset_id IS NULL THEN 'catalogue' ELSE 'file' END,coalesce(v.status,'unchecked'),coalesce(f.size,length(a.body))`+extra+` FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id LEFT JOIN companion_all_verifications v ON v.asset_id=a.asset_id`+joins+` WHERE a.podcast_id=? AND a.state='retained' AND a.asset_id>? ORDER BY a.asset_id LIMIT 501`, podcast, after)

		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v companionListEntry
			if e = rows.Scan(&v.Asset, &v.Kind, &v.Storage, &v.Status, &v.Size, &v.RepairTransaction, &v.RepairState); e != nil {
				return e
			}
			out.Rows = append(out.Rows, v)
		}
		return rows.Err()
	})
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return out, e
	}
	if len(out.Rows) > 500 {
		out.Rows = out.Rows[:500]
		out.Next = out.Rows[499].Asset
	}
	return out, nil
}
