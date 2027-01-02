package podcairn

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// A repair never consults a current publisher locator. The exact native backup
// is independently checked against the existing protected file claim.
type companionFileRepair struct {
	companionFileClaim
	txn, mode, manifest, authority, token, phase string
	expires                                      sql.NullInt64
	generation, source                           int64
	parent, stage, old                           intentIdentity
	oldHash                                      string
	oldSize                                      int64
	restored, held                               bool
	aside                                        asideFile
}

func companionRepairStage(txn string) string { return txn + ".companion-repair" }
func companionFileRepairToken(v companionFileRepair, token string) string {
	fields := []string{v.txn, v.podcast, v.id, v.hash, strconv.FormatInt(v.size, 10), v.mode, v.manifest, v.authority, strconv.FormatInt(v.expires.Int64, 10), strconv.FormatInt(v.generation, 10), strconv.FormatInt(v.source, 10), v.parent.mount, v.parent.device, v.parent.inode, v.stage.mount, v.stage.device, v.stage.inode, v.old.mount, v.old.device, v.old.inode, v.oldHash, strconv.FormatInt(v.oldSize, 10), token}
	if v.aside.set() {
		fields = append(fields, v.aside.String())
	}
	b, _ := json.Marshal(fields)
	return catalogueDigest(b)
}
func loadCompanionFileRepair(ctx context.Context, c *catalogue, txn string) (companionFileRepair, error) {
	v := companionFileRepair{txn: txn}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,podcast_id,expected_sha256,size,mode,backup_manifest_sha256,authority,coalesce(token_sha256,''),expires_at,phase,generation,source_generation,dir_mount,dir_device,dir_inode,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,''),coalesce(old_sha256,''),coalesce(old_size,0),restored,held FROM companion_file_repairs WHERE txn_id=?`, txn).Scan(&v.id, &v.podcast, &v.hash, &v.size, &v.mode, &v.manifest, &v.authority, &v.token, &v.expires, &v.phase, &v.generation, &v.source, &v.parent.mount, &v.parent.device, &v.parent.inode, &v.stage.mount, &v.stage.device, &v.stage.inode, &v.old.mount, &v.old.device, &v.old.inode, &v.oldHash, &v.oldSize, &v.restored, &v.held)
	})
	v.authority, v.aside = splitAside(v.authority)
	return v, e
}
func loadCompanionRepairClaim(ctx context.Context, q catalogueQuery, podcast, asset string) (companionFileRepair, error) {
	v := companionFileRepair{companionFileClaim: companionFileClaim{podcast: podcast, id: asset}}
	e := q.QueryRowContext(ctx, `SELECT a.sha256,f.size,p.generation,p.source_generation FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.podcast_id=? AND a.asset_id=? AND a.state='retained' AND p.held_reason IS NULL AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)`, podcast, asset).Scan(&v.hash, &v.size, &v.generation, &v.source)
	if e != nil || !validCompanionID(v.hash) || v.size <= 0 || v.size > maxRetainedCompanionBytes {
		return v, errRepairHeld
	}
	return v, nil
}
func readCompanionRepairClaim(ctx context.Context, c *catalogue, podcast, asset string) (v companionFileRepair, e error) {
	e = c.read(ctx, func(q *sql.Conn) error { v, e = loadCompanionRepairClaim(ctx, q, podcast, asset); return e })
	return
}
func (v companionFileRepair) target(ctx context.Context, r *archiveRoots) (*os.File, error) {
	d, _, e := repairOwnedDir(ctx, r, protectedFolder(v.podcast), v.podcast, true, v.parent)
	return d, e
}
func (v companionFileRepair) recheckParent(ctx context.Context, r *archiveRoots) error {
	d, e := v.target(ctx, r)
	if d != nil {
		d.Close()
	}
	return e
}
func (v companionFileRepair) verificationTarget() verificationTarget {
	return verificationTarget{podcast: v.podcast, folder: protectedFolder(v.podcast), name: companionFilename(v.id), hash: v.hash, size: v.size, protected: true}
}

// Check the exact named inode and stable digest, not a byte-equal foreign
// occupant. The bounded old-file size may differ from the original baseline.
func observeCompanionRepairFile(ctx context.Context, d *os.File, name string) (*intentFile, string, error) {
	f, e := inspectIntentFile(d, name)
	if e != nil || f == nil {
		return f, "", e
	}
	fail := func() (*intentFile, string, error) { f.close(); return nil, "", errRepairHeld }
	if f.links != 1 || !privateRegular(f.file) || f.size < 0 || f.size > maxRetainedCompanionBytes {
		return fail()
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return fail()
	}
	h, e := digestIntentFileBounded(ctx, f, maxRetainedCompanionBytes)
	if e != nil {
		if !diskRefuses(ctx, f) {
			return fail()
		}
		h = unreadableContent
	}
	other, e := inspectIntentFile(d, name)
	defer other.close()
	if e != nil || !other.matches(f.id) || unix.Fstat(int(other.file.Fd()), &after) != nil || !statStable(before, after) {
		return fail()
	}
	return f, h, nil
}
func observeCompanionRepairTarget(ctx context.Context, r *archiveRoots, v *companionFileRepair, qualify exchangeQualification) (*os.File, string, error) {
	d, parent, e := repairOwnedDir(ctx, r, protectedFolder(v.podcast), v.podcast, true, intentIdentity{})
	if e != nil {
		return nil, "held", e
	}
	fail := func(status string, e error) (*os.File, string, error) { d.Close(); return nil, status, e }
	v.parent = parent
	name := companionFilename(v.id)
	f, h, e := observeCompanionRepairFile(ctx, d, name)
	defer f.close()
	if e != nil || checkFinalNames(ctx, d, name, f != nil) != nil || v.recheckParent(ctx, r) != nil {
		return fail("held", errRepairHeld)
	}
	if f == nil {
		if v.mode != "missing-exact" {
			return fail("missing", errRepairHeld)
		}
		return d, "missing", nil
	}
	if f.size == v.size && h == v.hash {
		return fail("already-exact", errRepairHeld)
	}
	if h == unreadableContent {
		if v.mode != "missing-exact" {
			return fail("unreadable", errRepairHeld)
		}
		v.aside = asideOf(f)
		return d, "unreadable", nil
	}
	if v.mode != "damaged-exact" {
		return fail("mismatch", errRepairHeld)
	}
	if qualify == nil || qualify(r.staging, d) != nil {
		return fail("exchange-unqualified", errRepairUnsupported)
	}
	v.old = f.id
	v.oldHash = h
	v.oldSize = f.size
	return d, "mismatch", nil
}
func companionRepairReservations(ctx context.Context, tx *sql.Tx) (count int, total int64, e error) {
	e = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM intents WHERE kind='repair' AND held_reason IS NULL)+(SELECT count(*) FROM companion_blob_repair_previews)+(SELECT count(*) FROM companion_file_repairs WHERE restored=0 AND held=0),(SELECT coalesce(sum(reserved_bytes),0) FROM intents WHERE kind='repair' AND held_reason IS NULL)+(SELECT coalesce(sum(length(candidate)),0) FROM companion_blob_repair_previews)+(SELECT coalesce(sum(size),0) FROM companion_file_repairs WHERE restored=0 AND held=0)`).Scan(&count, &total)
	return
}
func companionRepairOldSize(v companionFileRepair) any {
	if v.old.inode == "" {
		return nil
	}
	return v.oldSize
}

// A stopped-writer preview records its intent before scratch creation and
// records the opened inode before writing candidate bytes. A crash before
// identity recording holds an occupied unknown name rather than adopting it.
func previewCompanionFileRepair(ctx context.Context, r *archiveRoots, v companionFileRepair, d *os.File, bd *os.File, bs unix.Stat_t, fault acquisitionFault) (report companionRepairReport, result error) {
	report = companionRepairReport{Asset: v.id, Storage: "file", Mode: v.mode, Source: "backup", Expected: v.hash, Observed: v.oldHash, ObservedSize: v.oldSize, CandidateSize: &v.size}
	var e error
	v.txn, e = randomName("")
	if e != nil {
		return report, e
	}
	token, e := randomName("")
	if e != nil {
		return report, e
	}
	v.authority = localRepairAuthority()
	name := companionRepairStage(v.txn)
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		current, e := loadCompanionRepairClaim(ctx, tx, v.podcast, v.id)
		if e != nil || current.hash != v.hash || current.size != v.size || current.generation != v.generation || current.source != v.source {
			return errRepairHeld
		}
		count, total, e := companionRepairReservations(ctx, tx)
		if e != nil {
			return e
		}
		if count >= 2 || total > maxRepairReservationBytes-v.size {
			return errBudget
		}
		return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_file_repairs(txn_id,asset_id,podcast_id,generation,source_generation,expected_sha256,size,mode,dir_mount,dir_device,dir_inode,old_mount,old_device,old_inode,old_sha256,old_size,backup_manifest_sha256,authority,phase) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'receiving')`, v.txn, v.id, v.podcast, v.generation, v.source, v.hash, v.size, v.mode, v.parent.mount, v.parent.device, v.parent.inode, dbText(v.old.mount), dbText(v.old.device), dbText(v.old.inode), dbText(v.oldHash), companionRepairOldSize(v), v.manifest, v.authority+v.aside.String()))
	})
	if e != nil {
		return report, e
	}
	report.Transaction = v.txn
	if e = tripAcquisition(fault, "companion-repair-intent"); e != nil {
		return report, e
	}
	stage, e := openRegularAt(r.staging, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return report, e
	}
	defer stage.Close()
	if e = tripAcquisition(fault, "companion-repair-created"); e != nil {
		return report, e
	}
	f, e := inspectIntentFile(r.staging, name)
	if e != nil || f == nil {
		f.close()
		return report, errRepairHeld
	}
	a, ea := stage.Stat()
	b, eb := f.file.Stat()
	v.stage = f.id
	valid := ea == nil && eb == nil && os.SameFile(a, b) && privateRegular(f.file) && f.links == 1
	f.close()
	if !valid {
		return report, errRepairHeld
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET stage_mount=?,stage_device=?,stage_inode=? WHERE txn_id=? AND phase='receiving' AND stage_inode IS NULL`, v.stage.mount, v.stage.device, v.stage.inode, v.txn))
	}); e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "companion-repair-identified"); e != nil {
		return report, e
	}
	h, e := hashInventoryFile(ctx, bd, companionFilename(v.id), bs, stage)
	if e != nil || h != v.hash {
		return report, errRepairHeld
	}
	if !privateRegular(stage) || stage.Sync() != nil || stage.Close() != nil || r.staging.Sync() != nil {
		return report, errRepairHeld
	}
	v.expires = sql.NullInt64{Int64: time.Now().Add(repairPreviewLifetime).UnixMilli(), Valid: true}
	v.token = companionFileRepairToken(v, token)
	if state, e := companionRepairTopology(ctx, r, d, v); e != nil || state != v.previewed() {
		return report, errRepairHeld
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET phase='preview',token_sha256=?,expires_at=? WHERE txn_id=? AND phase='receiving' AND stage_inode=?`, v.token, v.expires, v.txn, v.stage.inode))
	}); e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "companion-repair-preview"); e != nil {
		return report, e
	}
	report.Token = token
	report.Expires = catalogueTime(v.expires).Format(time.RFC3339Nano)
	report.Status = "awaiting-confirmation"
	return report, nil
}

// previewed is the state that an approval covers: no file, or the one that the
// disk couldn't read.
func (v companionFileRepair) previewed() string {
	if v.aside.set() {
		return "unreadable"
	}
	return "pre"
}

// The journal identifies both pre/post states of an exchange and the one
// no-replace rename. The old inode is not removed before durable history.
func companionRepairTopology(ctx context.Context, r *archiveRoots, d *os.File, v companionFileRepair) (string, error) {
	name := companionFilename(v.id)
	stage := companionRepairStage(v.txn)
	s, sh, e := observeCompanionRepairFile(ctx, r.staging, stage)
	defer s.close()
	if e != nil {
		return "", e
	}
	f, fh, e := observeCompanionRepairFile(ctx, d, name)
	defer f.close()
	if e != nil || checkFinalNames(ctx, d, name, f != nil) != nil || v.recheckParent(ctx, r) != nil {
		return "", errRepairHeld
	}
	candidate := func(f *intentFile, h string) bool { return f.matches(v.stage) && f.size == v.size && h == v.hash }
	old := func(f *intentFile, h string) bool { return f.matches(v.old) && f.size == v.oldSize && h == v.oldHash }
	if v.mode == "missing-exact" {
		kept := true // see inspectRepairTopology
		if v.aside.set() {
			if kept, e = v.aside.kept(r, v.txn); e != nil {
				return "", errRepairHeld
			}
		}
		if f == nil && kept && candidate(s, sh) {
			return "pre", nil
		}
		if s == nil && (kept || v.phase == "cleanup") && candidate(f, fh) {
			return "post", nil
		}
		if fh == unreadableContent && !kept && v.aside.inPlace(f) && candidate(s, sh) {
			return "unreadable", nil
		}
	}
	if v.mode == "damaged-exact" && v.stage != v.old {
		if candidate(s, sh) && old(f, fh) {
			return "pre", nil
		}
		if candidate(f, fh) && old(s, sh) {
			return "post", nil
		}
		if candidate(f, fh) && s == nil && v.phase == "cleanup" {
			return "cleaned", nil
		}
	}
	return "", errRepairHeld
}
func holdCompanionRepair(ctx context.Context, r *archiveRoots, v companionFileRepair) error {
	if !v.held {
		if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET held=1 WHERE txn_id=? AND restored=0`, v.txn))
		}); e != nil {
			return e
		}
	}
	return errRepairHeld
}
func resumeCompanionRepair(ctx context.Context, r *archiveRoots, v *companionFileRepair) error {
	if v.restored {
		return errRepairHeld
	}
	if !v.held {
		return nil
	}
	e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		count, total, e := companionRepairReservations(ctx, tx)
		if e != nil {
			return e
		}
		if count >= 2 || total > maxRepairReservationBytes-v.size {
			return errBudget
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET held=0 WHERE txn_id=? AND restored=0 AND held=1`, v.txn))
	})
	if e == nil {
		v.held = false
	}
	return e
}
func cancelCompanionFileRepair(ctx context.Context, r *archiveRoots, v companionFileRepair) error {
	if v.restored || v.phase != "receiving" && v.phase != "preview" && v.phase != "cancel_cleanup" {
		return errRepairHeld
	}
	name := companionRepairStage(v.txn)
	f, e := inspectIntentFile(r.staging, name)
	defer f.close()
	if e != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	if f != nil {
		if !f.scratch(v.stage) || f.links != 1 || f.size < 0 || f.size > v.size || !privateRegular(f.file) {
			return holdCompanionRepair(ctx, r, v)
		}
		h, e := digestIntentFileBounded(ctx, f, maxRetainedCompanionBytes)
		if e != nil || v.phase != "receiving" && (h != v.hash || f.size != v.size) {
			return holdCompanionRepair(ctx, r, v)
		}
		if v.phase == "preview" {
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET phase='cancel_cleanup' WHERE txn_id=? AND phase='preview' AND restored=0`, v.txn))
			}); e != nil {
				return e
			}
			v.phase = "cancel_cleanup"
		}
		// Reopen after the durable cancellation boundary. Only the exact recorded
		// private inode can be unlinked; no final path is involved.
		check, e := inspectIntentFile(r.staging, name)
		defer check.close()
		if e != nil || !check.scratch(v.stage) || check.links != 1 || !privateRegular(check.file) || check.size != f.size {
			return holdCompanionRepair(ctx, r, v)
		}
		if actual, e := digestIntentFileBounded(ctx, check, maxRetainedCompanionBytes); e != nil || actual != h {
			return holdCompanionRepair(ctx, r, v)
		}
		if unix.Unlinkat(int(r.staging.Fd()), name, 0) != nil {
			return holdCompanionRepair(ctx, r, v)
		}
	} else if v.phase == "preview" {
		return holdCompanionRepair(ctx, r, v)
	}
	if r.staging.Sync() != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_file_repairs WHERE txn_id=? AND phase=? AND restored=0`, v.txn, v.phase))
	})
}

func finishCompanionFileRepair(ctx context.Context, r *archiveRoots, v companionFileRepair, qualify exchangeQualification, fault acquisitionFault) error {
	if v.restored || v.phase != "approved" && v.phase != "cleanup" {
		return errRepairHeld
	}
	// What can't be read of an approval, such as a damaged record of the file to
	// set aside, is left in the authority. It then covers nothing.
	if !validRepairAuthority(v.authority) {
		return holdCompanionRepair(ctx, r, v)
	}
	d, e := v.target(ctx, r)
	if e != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	defer d.Close()
	state, e := companionRepairTopology(ctx, r, d, v)
	if e != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	current, e := readCompanionRepairClaim(ctx, r.catalogue, v.podcast, v.id)
	if e != nil || current.hash != v.hash || current.size != v.size {
		return holdCompanionRepair(ctx, r, v)
	}
	if e = resumeCompanionRepair(ctx, r, &v); e != nil {
		return e
	}
	name := companionFilename(v.id)
	stage := companionRepairStage(v.txn)
	if v.phase == "approved" {
		if state == "pre" || state == "unreadable" {
			if current.generation != v.generation || current.source != v.source {
				// The exact approved candidate is still unpublished; changed authority
				// cannot authorize publication. Cancel only the known private candidate.
				if e = v.aside.settle(r, d, v.txn, fault); e != nil {
					if errors.Is(e, errRepairHeld) {
						return holdCompanionRepair(ctx, r, v)
					}
					return e
				}
				if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET phase='cancel_cleanup' WHERE txn_id=? AND phase='approved'`, v.txn))
				}); e != nil {
					return e
				}
				v.phase = "cancel_cleanup"
				v.aside.logKept(r, v.txn)
				if e = cancelCompanionFileRepair(ctx, r, v); e != nil {
					return e
				}
				return errRepairHeld
			}
			if state == "unreadable" {
				if e = tripAcquisition(fault, "companion-repair-before-aside"); e != nil {
					return e
				}
				if v.aside.setAside(ctx, r, d, name, v.txn) != nil {
					return holdCompanionRepair(ctx, r, v)
				}
				if e = tripAcquisition(fault, "companion-repair-after-aside"); e != nil {
					return e
				}
				if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET authority=? WHERE txn_id=? AND phase='approved' AND restored=0`, v.authority+v.aside.String(), v.txn))
				}); e != nil {
					return e
				}
				if e = tripAcquisition(fault, "companion-repair-aside-recorded"); e != nil {
					return e
				}
			}
			if e = v.aside.syncAside(r, d, v.txn, fault); e != nil {
				if errors.Is(e, errRepairHeld) {
					return holdCompanionRepair(ctx, r, v)
				}
				return e
			}
			flags := uint(unix.RENAME_NOREPLACE)
			if v.mode == "damaged-exact" {
				if qualify == nil || qualify(r.staging, d) != nil {
					return holdCompanionRepair(ctx, r, v)
				}
				flags = unix.RENAME_EXCHANGE
			}
			if e = tripAcquisition(fault, "companion-repair-before-publication"); e != nil {
				return e
			}
			if state, e = companionRepairTopology(ctx, r, d, v); e != nil || state != "pre" {
				return holdCompanionRepair(ctx, r, v)
			}
			if unix.Renameat2(int(r.staging.Fd()), stage, int(d.Fd()), name, flags) != nil {
				return holdCompanionRepair(ctx, r, v)
			}
			if e = tripAcquisition(fault, "companion-repair-after-publication"); e != nil {
				return e
			}
		} else if state != "post" {
			return holdCompanionRepair(ctx, r, v)
		}
		if d.Sync() != nil || r.staging.Sync() != nil {
			return holdCompanionRepair(ctx, r, v)
		}
		if state, e = companionRepairTopology(ctx, r, d, v); e != nil || state != "post" {
			return holdCompanionRepair(ctx, r, v)
		}
		now := time.Now().UnixMilli()
		e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_file_observations(asset_id,observed_sha256,status,checked_at) VALUES(?,?,'verified',?) ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, v.id, v.hash, now)); e != nil {
				return e
			}
			if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_file_repair_history(txn_id,asset_id,expected_sha256,size,mode,observed_sha256,observed_size,backup_manifest_sha256,authority,repaired_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, v.txn, v.id, v.hash, v.size, v.mode, dbText(v.oldHash), companionRepairOldSize(v), v.manifest, v.authority, now)); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET phase='cleanup' WHERE txn_id=? AND phase='approved' AND restored=0`, v.txn))
		})
		if e != nil {
			return e
		}
		v.phase = "cleanup"
		if e = tripAcquisition(fault, "companion-repair-committed"); e != nil {
			return e
		}
	}
	var history bool
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_repair_history WHERE txn_id=? AND asset_id=? AND expected_sha256=? AND size=? AND mode=? AND observed_sha256 IS ? AND observed_size IS ? AND backup_manifest_sha256=? AND authority=?)`, v.txn, v.id, v.hash, v.size, v.mode, dbText(v.oldHash), companionRepairOldSize(v), v.manifest, v.authority).Scan(&history)
	})
	if e != nil || !history {
		return holdCompanionRepair(ctx, r, v)
	}
	state, e = companionRepairTopology(ctx, r, d, v)
	if e != nil || state != "post" && state != "cleaned" {
		return holdCompanionRepair(ctx, r, v)
	}
	if v.mode == "damaged-exact" && state == "post" {
		if e = tripAcquisition(fault, "companion-repair-before-cleanup"); e != nil {
			return e
		}
		if state, e = companionRepairTopology(ctx, r, d, v); e != nil || state != "post" {
			return holdCompanionRepair(ctx, r, v)
		}
		if unix.Unlinkat(int(r.staging.Fd()), stage, 0) != nil {
			return holdCompanionRepair(ctx, r, v)
		}
		if e = tripAcquisition(fault, "companion-repair-after-cleanup"); e != nil {
			return e
		}
	}
	if r.staging.Sync() != nil || d.Sync() != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	state, e = companionRepairTopology(ctx, r, d, v)
	if e != nil || v.mode == "damaged-exact" && state != "cleaned" || v.mode == "missing-exact" && state != "post" {
		return holdCompanionRepair(ctx, r, v)
	}
	if v.mode == "missing-exact" && v.aside.discard(r, v.txn) != nil {
		return holdCompanionRepair(ctx, r, v)
	}
	v.aside.logKept(r, v.txn)
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_file_repairs WHERE txn_id=? AND phase='cleanup' AND restored=0`, v.txn))
	})
}

func runLocalCompanionFileRepair(ctx context.Context, r *archiveRoots, podcast string, req localRequest, qualify exchangeQualification, fault acquisitionFault) (report companionRepairReport, result error) {
	report.Asset = req.Companion
	report.Storage = "file"
	mode := req.RepairMode
	if mode == "" {
		mode = "missing-exact"
	}
	report.Mode = mode
	report.Source = "backup"
	if mode != "missing-exact" && mode != "damaged-exact" {
		return report, errSettings
	}
	// Reserve candidate disk capacity before the podcast lock. The durable
	// reservation bounds preview slots across all audio and companion paths.
	if req.Action == "companion-repair-preview" {
		v, e := companionClaim(ctx, r.catalogue, podcast, req.Companion)
		if e != nil {
			return report, e
		}
		release, e := reserveArchiveDisk(ctx, r, r.staging, v.size+8192)
		if e != nil {
			return report, e
		}
		defer release()
	}
	unlock, ok := claimPodcast(ctx, podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	switch req.Action {
	case "companion-repair-plan", "companion-repair-preview":
		v, e := readCompanionRepairClaim(ctx, r.catalogue, podcast, req.Companion)
		if e != nil {
			return report, e
		}
		v.mode = mode
		report.Expected = v.hash
		report.CandidateSize = &v.size
		d, status, e := observeCompanionRepairTarget(ctx, r, &v, qualify)
		report.Status = status
		report.Unreadable = e == nil && status == "unreadable"
		report.Observed = v.oldHash
		report.ObservedSize = v.oldSize
		if e != nil {
			return report, e
		}
		defer d.Close()
		bd, bs, manifest, e := repairBackupEntry(ctx, r, r.configuration.RepairBackupDir, v.verificationTarget())
		if e != nil {
			report.Status = "exact-backup-unavailable"
			return report, e
		}
		defer bd.Close()
		source, e := inspectIntentFile(bd, companionFilename(v.id))
		if e != nil || source == nil || !privateRegular(source.file) {
			source.close()
			report.Status = "exact-backup-unavailable"
			return report, errRepairHeld
		}
		source.close()
		v.manifest = manifest
		if req.Action == "companion-repair-plan" {
			h, e := hashInventoryFile(ctx, bd, companionFilename(v.id), bs, nil)
			if e != nil || h != v.hash {
				report.Status = "exact-backup-unavailable"
				return report, errRepairHeld
			}
			report.Status = "exact-backup-available"
			return report, nil
		}
		unreadable := report.Unreadable
		report, e = previewCompanionFileRepair(ctx, r, v, d, bd, bs, fault)
		report.Unreadable = unreadable
		return report, e
	case "companion-repair-confirm", "companion-repair-cancel":
		if !validRootBinding(req.Transaction) {
			return report, errSettings
		}
		v, e := loadCompanionFileRepair(ctx, r.catalogue, req.Transaction)
		if e != nil || v.id != req.Companion || v.podcast != podcast || v.authority != localRepairAuthority() || v.restored {
			return report, errRepairHeld
		}
		report.Transaction = v.txn
		if req.Action == "companion-repair-cancel" {
			if e = cancelCompanionFileRepair(ctx, r, v); e != nil {
				return report, e
			}
			report.Status = "cancelled"
			return report, nil
		}
		if !req.Confirm || !validRootBinding(req.Token) || v.phase != "preview" || v.mode != mode || subtle.ConstantTimeCompare([]byte(v.token), []byte(companionFileRepairToken(v, req.Token))) != 1 {
			return report, errRepairHeld
		}
		if !repairExpiryValid(v.expires, time.Now()) {
			return report, errRepairHeld
		}
		current, e := readCompanionRepairClaim(ctx, r.catalogue, podcast, v.id)
		if e != nil || current.hash != v.hash || current.size != v.size || current.generation != v.generation || current.source != v.source {
			return report, errRepairHeld
		}
		d, e := v.target(ctx, r)
		if e != nil {
			return report, e
		}
		defer d.Close()
		if state, e := companionRepairTopology(ctx, r, d, v); e != nil || state != v.previewed() || v.mode == "damaged-exact" && (qualify == nil || qualify(r.staging, d) != nil) {
			return report, errRepairHeld
		}
		if e = resumeCompanionRepair(ctx, r, &v); e != nil {
			return report, e
		}
		e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if !repairExpiryValid(v.expires, time.Now()) {
				return errRepairHeld
			}
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET phase='approved' WHERE txn_id=? AND phase='preview' AND token_sha256=? AND restored=0 AND held=0`, v.txn, v.token))
		})
		if e != nil {
			return report, e
		}
		v.phase = "approved"
		if e = tripAcquisition(fault, "companion-repair-approved"); e != nil {
			return report, e
		}
		if e = finishCompanionFileRepair(ctx, r, v, qualify, fault); e != nil {
			return report, e
		}
		report.Status = "restored"
		return report, nil
	}
	return report, errSettings
}

// Only expired/unpublished scratch and previously approved work reconcile.
// A valid live preview never publishes during startup or scheduler recovery.
func reconcileCompanionFileRepair(ctx context.Context, r *archiveRoots, txn string, qualify exchangeQualification) error {
	v, e := loadCompanionFileRepair(ctx, r.catalogue, txn)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if v.restored {
		return errRepairHeld
	}
	switch v.phase {
	case "receiving", "cancel_cleanup":
		return cancelCompanionFileRepair(ctx, r, v)
	case "preview":
		expiry := catalogueTime(v.expires)
		if !v.expires.Valid {
			return holdCompanionRepair(ctx, r, v)
		}
		if !time.Now().UTC().Before(expiry) {
			return cancelCompanionFileRepair(ctx, r, v)
		}
		return nil
	case "approved", "cleanup":
		return finishCompanionFileRepair(ctx, r, v, qualify, nil)
	}
	return errRepairHeld
}
func recoverCompanionFileRepairs(ctx context.Context, r *archiveRoots) error {

	cursor := ""
	for {
		var txn, podcast string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT txn_id,podcast_id FROM companion_file_repairs WHERE restored=0 AND txn_id>? ORDER BY txn_id LIMIT 1`, cursor).Scan(&txn, &podcast)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		cursor = txn
		unlock, ok := tryLockPodcast(podcast)
		if !ok {
			continue
		}
		e = reconcileCompanionFileRepair(ctx, r, txn, qualifiedRepairExchange)
		unlock()
		if e != nil {
			if r.catalogue.recoveryRequired() || ctx.Err() != nil {
				return e
			}
			slog.Warn("an interrupted repair of an extra could not be cleaned up yet", "podcast", publicID(podcast), "reason", failureReason(e))
		}
	}
}
func (s *archiveScheduler) retryCompanionFileRepair(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.recoveryRequired() {
		return
	}
	var txn, podcast string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT txn_id,podcast_id FROM companion_file_repairs WHERE restored=0 AND (phase!='preview' OR expires_at<=?) ORDER BY txn_id<=?,txn_id LIMIT 1`, time.Now().UnixMilli(), s.companionRepairCursor).Scan(&txn, &podcast)
	})
	if e != nil {
		return
	}
	s.companionRepairCursor = txn
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return
	}
	defer unlock()
	if e = reconcileCompanionFileRepair(ctx, r, txn, qualifiedRepairExchange); e != nil {
		slog.Warn("an interrupted repair of an extra could not be checked again", "podcast", publicID(podcast), "reason", failureReason(e))
	}
}
