package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// Cancellation is a distinct, unapproved transaction phase. Capture the
// exact private scratch identities and stable content before any unlink.
// Neither a filename nor an absent name before this phase is cleanup authority.
type repairScratchProof struct {
	hash  string
	size  int64
	mode  uint32
	stamp string
}

// Only retry the catalogue's pre-operation TryLock rejection. Never retry
// an uncertain commit or a filesystem operation. This runs in bounded worker
// cleanup, not request admission, and holds no catalogue lock while waiting.
func retryRepairCatalogue(ctx context.Context, operation func(context.Context) error) error {
	retryCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	for {
		if retryCtx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errWriterBusy
		}
		// Use the caller's operation deadline; the retry deadline only bounds
		// lock admission and must not cancel an in-flight SQLite commit.
		e := operation(ctx)
		if !errors.Is(e, errWriterBusy) {
			return e
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-retryCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errWriterBusy
		case <-timer.C:
		}
	}
}

func loadRepairForCleanup(ctx context.Context, c *catalogue, id string) (v repairIntent, result error) {
	result = retryRepairCatalogue(ctx, func(ctx context.Context) error {
		var e error
		v, e = loadRepair(ctx, c, id)
		return e
	})
	return
}

func holdRepairScratch(ctx context.Context, r *archiveRoots, id, reason string) error {
	return retryRepairCatalogue(ctx, func(ctx context.Context) error {
		return holdRepair(ctx, r, id, reason)
	})
}

// A freed inode number can be reused, even by an equal-byte replacement.
// Include stable mtime/ctime in scratch authority; ctime is not birth time.
func repairScratchStamp(f *intentFile) (string, error) {
	var st unix.Stat_t
	if f == nil || unix.Fstat(int(f.file.Fd()), &st) != nil || st.Size != f.size || uint64(st.Nlink) != f.links || st.Mode&07777 != f.mode || !serviceOwned(st) || !noExtendedACL(int(f.file.Fd()), false) {
		return "", errRepairHeld
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), nil
}

func inspectRepairScratch(ctx context.Context, r *archiveRoots, name string, id intentIdentity, raw bool, mode uint32) (repairScratchProof, error) {
	var p repairScratchProof
	f, e := inspectIntentFile(r.staging, name)
	defer f.close()
	if e != nil {
		return p, e
	}
	if f == nil && id.inode == "" {
		return p, nil
	}
	limit := int64(maxEpisodeBytes)
	if raw {
		limit++
	} // the checked input reader consumes at most one excess byte
	if !f.matches(id) || f.links != 1 || (f.mode != privateFileMode && (raw || f.mode != mode)) || f.size < 0 || f.size > limit {
		return p, errRepairHeld
	}
	stamp, e := repairScratchStamp(f)
	if e != nil {
		return p, e
	}
	h, e := digestIntentFileBounded(ctx, f, limit)
	if e != nil {
		return p, e
	}
	if e = f.file.Sync(); e != nil {
		return p, e
	}
	// Reopen the name and re-prove it after syncing, not just the old fd.
	cur, e := inspectIntentFile(r.staging, name)
	defer cur.close()
	if e != nil || !cur.matches(id) || cur.links != 1 || cur.mode != f.mode || cur.size != f.size {
		return p, errRepairHeld
	}
	h2, e := digestIntentFileBounded(ctx, cur, limit)
	if e != nil || h2 != h {
		return p, errRepairHeld
	}
	currentStamp, e := repairScratchStamp(cur)
	if e != nil || currentStamp != stamp {
		return p, errRepairHeld
	}
	return repairScratchProof{h, f.size, f.mode, stamp}, nil
}

func repairScratchHeld(ctx context.Context, r *archiveRoots, v repairIntent) error {
	return retryRepairCatalogue(ctx, func(ctx context.Context) error {
		return r.catalogue.read(ctx, func(conn *sql.Conn) error {
			var held bool
			if e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM staging_holds WHERE basename IN (?,?))`, v.stage, v.id+".raw").Scan(&held); e != nil {
				return e
			}
			if held {
				return errRepairHeld
			}
			return nil
		})
	})
}

func cancelRepairPreview(ctx context.Context, r *archiveRoots, v repairIntent) error {
	return beginRepairCancellation(ctx, r, v, false, nil)
}

// Live failure cleanup may inspect incomplete but positively recorded scratch.
// Startup cannot infer that an unfinished file is the output of an ordinary
// failed transfer: retain those uncertain files unless cancellation had
// already durably established their exact cleanup proof.
func beginRepairCancellation(ctx context.Context, r *archiveRoots, v repairIntent, partial bool, fault acquisitionFault) (result error) {
	if v.phase != "repair_preview" || v.hold != "" || !validRootBinding(v.id) || !validRepairMode(v.mode) || v.stage != v.id+".mp3" || v.approved != "" || v.fingerprint != "" {
		return errRepairHeld
	}
	if !validRepairAuthority(v.authority) {
		return holdRepairScratch(ctx, r, v.id, "repair-cancel-authority-changed")
	}
	if v.rawRemoval {
		// The upstream preparation already recorded both exact scratch proofs.
		// A raw name removed after that decision is not unknown evidence.
		// Do not replace the proofs with a new observation of an absent name.
		return commitRepairCancellation(ctx, r, v, fault, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_cancel_cleanup' WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND repair_source_kind='upstream' AND held_reason IS NULL AND prepared_sha256 IS NULL AND cancel_stage_sha256 IS NOT NULL AND cancel_raw_sha256 IS NOT NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL`, v.id))
		})
	}
	if !partial && v.hash == "" && (v.stageID.inode != "" || v.rawID.inode != "") {
		return holdRepairScratch(ctx, r, v.id, "repair-preview-uncertain")
	}
	if e := repairScratchHeld(ctx, r, v); e != nil {
		if errors.Is(e, errRepairHeld) {
			return holdRepairScratch(ctx, r, v.id, "repair-scratch-held")
		}
		return e
	}
	raw, e := inspectRepairScratch(ctx, r, v.id+".raw", v.rawID, true, privateFileMode)
	if e != nil || (!partial && raw.hash != "") {
		return holdRepairScratch(ctx, r, v.id, "repair-raw-uncertain")
	}
	stage, e := inspectRepairScratch(ctx, r, v.stage, v.stageID, false, r.permissions.fileMode(v.protected))
	if e != nil || (v.hash != "" && (stage.hash != v.hash || stage.size != v.size || stage.mode != r.permissions.fileMode(v.protected))) || stage.size > v.reserved {
		return holdRepairScratch(ctx, r, v.id, "repair-preview-uncertain")
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	// NULL proof means the name and its recorded identity were both absent.
	values := func(p repairScratchProof) (any, any, any, any) {
		if p.hash == "" {
			return nil, nil, nil, nil
		}
		return p.hash, p.size, p.mode, p.stamp
	}
	sh, ss, sm, st := values(stage)
	rh, rs, _, rt := values(raw)
	return commitRepairCancellation(ctx, r, v, fault, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_cancel_cleanup',cancel_stage_sha256=?,cancel_stage_size=?,cancel_stage_mode=?,cancel_stage_stamp=?,cancel_raw_sha256=?,cancel_raw_size=?,cancel_raw_stamp=? WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND held_reason IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL AND cancel_raw_sha256 IS NULL AND cancel_stage_sha256 IS NULL`, sh, ss, sm, st, rh, rs, rt, v.id))
	})
}

func commitRepairCancellation(ctx context.Context, r *archiveRoots, v repairIntent, fault acquisitionFault, decision func(*sql.Tx) error) (result error) {
	e := retryRepairCatalogue(ctx, func(ctx context.Context) error { return r.catalogue.write(ctx, decision) })
	if e != nil {
		return e
	}
	defer func() {
		if result != nil {
			if fault == nil && markOperationalJournal(ctx, r, v.id) {
				return
			}
			checkCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			current, check := loadRepairForCleanup(checkCtx, r.catalogue, v.id)
			if !errors.Is(check, sql.ErrNoRows) && (check != nil || current.hold == "") {
				r.catalogue.requireRecovery()
			}
		}
	}()
	if e = tripAcquisition(fault, "after-cancel-approval"); e != nil {
		return e
	}
	v.phase = "repair_cancel_cleanup"
	return finishRepairCancellation(ctx, r, v, fault)
}

func finishRepairCancellation(ctx context.Context, r *archiveRoots, v repairIntent, fault acquisitionFault) error {
	if v.phase != "repair_cancel_cleanup" || v.hold != "" || v.approved != "" || v.fingerprint != "" || !validRootBinding(v.id) || v.stage != v.id+".mp3" {
		return errRepairHeld
	}
	if !validRepairAuthority(v.authority) {
		return holdRepairScratch(ctx, r, v.id, "repair-cancel-authority-changed")
	}
	if e := repairScratchHeld(ctx, r, v); e != nil {
		if errors.Is(e, errRepairHeld) {
			return holdRepairScratch(ctx, r, v.id, "repair-scratch-held")
		}
		return e
	}
	var stage, raw repairScratchProof
	e := retryRepairCatalogue(ctx, func(ctx context.Context) error {
		return r.catalogue.read(ctx, func(conn *sql.Conn) error {
			return conn.QueryRowContext(ctx, `SELECT coalesce(cancel_stage_sha256,''),coalesce(cancel_stage_size,0),coalesce(cancel_stage_mode,0),coalesce(cancel_stage_stamp,''),coalesce(cancel_raw_sha256,''),coalesce(cancel_raw_size,0),coalesce(cancel_raw_stamp,'') FROM intents WHERE txn_id=? AND kind='repair' AND phase='repair_cancel_cleanup' AND held_reason IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL`, v.id).Scan(&stage.hash, &stage.size, &stage.mode, &stage.stamp, &raw.hash, &raw.size, &raw.stamp)
		})
	})
	if e != nil {
		return e
	}
	raw.mode = 0600
	files := []repairScratch{{v.stage, v.stageID, stage, false}, {v.id + ".raw", v.rawID, raw, true}}
	// Validate all remaining evidence before unlinking either name. A definite
	// absence after durable cancellation is allowed; a foreign name never is.
	for _, s := range files {
		if _, e = checkRepairScratch(ctx, r, s); e != nil {
			return holdRepairScratch(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
	}
	for _, s := range files {
		present, e := checkRepairScratch(ctx, r, s)
		if e != nil {
			return holdRepairScratch(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
		if !present {
			continue
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if e = unix.Unlinkat(int(r.staging.Fd()), s.name, 0); e != nil {
			return holdRepairScratch(ctx, r, v.id, "repair-cancel-unlink-failed")
		}
		step := "after-cancel-stage-unlink"
		if s.raw {
			step = "after-cancel-raw-unlink"
		}
		if e = tripAcquisition(fault, step); e != nil {
			return e
		}
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-cancel-sync"); e != nil {
		return e
	}
	// Confirm both names remain absent; never clear a foreign occupant.
	for _, s := range files {
		f, e := inspectIntentFile(r.staging, s.name)
		f.close()
		if e != nil || f != nil {
			return holdRepairScratch(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
	}
	return retryRepairCatalogue(ctx, func(ctx context.Context) error {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := forgetOtherReceipts(ctx, tx, v.episode); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='repair' AND phase='repair_cancel_cleanup' AND held_reason IS NULL AND approved_sha256 IS NULL`, v.id))
		})
	})
}

// A proof applies to exactly the recorded private name and inode. The
// caller must have durable authority before treating absence as completion.
type repairScratch struct {
	name  string
	id    intentIdentity
	proof repairScratchProof
	raw   bool
}

func checkRepairScratch(ctx context.Context, r *archiveRoots, s repairScratch) (bool, error) {
	f, e := inspectIntentFile(r.staging, s.name)
	defer f.close()
	if e != nil {
		return false, e
	}
	if f == nil {
		return false, nil
	}
	if s.proof.hash == "" || !f.matches(s.id) || f.links != 1 || f.mode != s.proof.mode || f.size != s.proof.size {
		return false, errRepairHeld
	}
	limit := int64(maxEpisodeBytes)
	if s.raw {
		limit++
	}
	stamp, e := repairScratchStamp(f)
	if e != nil || stamp != s.proof.stamp {
		return false, errRepairHeld
	}
	h, e := digestIntentFileBounded(ctx, f, limit)
	if e != nil || h != s.proof.hash {
		return false, errRepairHeld
	}
	stamp, e = repairScratchStamp(f)
	if e != nil || stamp != s.proof.stamp {
		return false, errRepairHeld
	}
	return true, nil
}

// Upstream preparation needs to discard raw scratch before returning a
// candidate. Persist both completed scratch proofs first. A crash before the
// ready commit can then only cancel, never publish or approve the candidate.
func removeRepairRaw(ctx context.Context, r *archiveRoots, id, rawHash string, rawSize int64, stageHash string, stageSize int64, fault acquisitionFault) error {
	v, e := loadRepairForCleanup(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if v.phase != "repair_preview" || v.sourceKind != "upstream" || v.hold != "" || v.hash != "" || v.token != "" || v.expires.Valid || v.approved != "" || v.fingerprint != "" || v.rawRemoval || !validRepairAuthority(v.authority) || v.stage != id+".mp3" || !validRootBinding(id) {
		return errRepairHeld
	}
	if e = repairScratchHeld(ctx, r, v); e != nil {
		return e
	}
	raw, e := inspectRepairScratch(ctx, r, id+".raw", v.rawID, true, privateFileMode)
	if e != nil || raw.hash != rawHash || raw.size != rawSize || raw.size <= 0 || raw.size > maxEpisodeBytes || raw.mode != 0600 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return holdRepairScratch(ctx, r, id, "repair-raw-evidence-changed")
	}
	stage, e := inspectRepairScratch(ctx, r, v.stage, v.stageID, false, r.permissions.fileMode(v.protected))
	if e != nil || stage.hash != stageHash || stage.size != stageSize || stage.size <= 0 || stage.size > v.reserved || stage.mode != r.permissions.fileMode(v.protected) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return holdRepairScratch(ctx, r, id, "repair-stage-evidence-changed")
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	e = retryRepairCatalogue(ctx, func(ctx context.Context) error {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET cancel_stage_sha256=?,cancel_stage_size=?,cancel_stage_mode=?,cancel_stage_stamp=?,cancel_raw_sha256=?,cancel_raw_size=?,cancel_raw_stamp=? WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND repair_source_kind='upstream' AND held_reason IS NULL AND prepared_sha256 IS NULL AND preview_token_sha256 IS NULL AND preview_expires_at IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL AND cancel_stage_sha256 IS NULL AND cancel_raw_sha256 IS NULL AND raw_mount=? AND raw_device=? AND raw_inode=? AND stage_mount=? AND stage_device=? AND stage_inode=?`, stage.hash, stage.size, stage.mode, stage.stamp, raw.hash, raw.size, raw.stamp, id, v.rawID.mount, v.rawID.device, v.rawID.inode, v.stageID.mount, v.stageID.device, v.stageID.inode))
		})
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-repair-raw-removal-decision"); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "before-raw-unlink"); e != nil {
		return e
	}
	// Revalidate both names under the podcast lock. Do not perform a new
	// unlink if the recorded candidate or raw scratch has changed.
	for _, s := range []repairScratch{{v.stage, v.stageID, stage, false}, {id + ".raw", v.rawID, raw, true}} {
		present, e := checkRepairScratch(ctx, r, s)
		if e != nil || !present {
			return errRepairHeld
		}
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if e = unix.Unlinkat(int(r.staging.Fd()), id+".raw", 0); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-raw-unlink"); e != nil {
		return e
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-raw-dir-sync"); e != nil {
		return e
	}
	f, e := inspectIntentFile(r.staging, id+".raw")
	defer f.close()
	if e != nil || f != nil {
		return errRepairHeld
	}
	return nil
}
