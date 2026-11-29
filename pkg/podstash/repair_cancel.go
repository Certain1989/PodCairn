package podstash

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// Cancellation is a distinct, unapproved transaction phase. Capture the
// exact private scratch identities and stable content before any unlink.
// Neither a filename nor an absent name before this phase is cleanup authority.
type repairScratchProof struct {
	hash string
	size int64
	mode uint32
}

func inspectRepairScratch(ctx context.Context, r *archiveRoots, name string, id intentIdentity, raw bool) (repairScratchProof, error) {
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
	if !f.matches(id) || f.links != 1 || (f.mode != 0600 && (raw || f.mode != 0640)) || f.size < 0 || f.size > limit {
		return p, errRepairHeld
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
	return repairScratchProof{h, f.size, f.mode}, nil
}

func repairScratchHeld(ctx context.Context, r *archiveRoots, v repairIntent) error {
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
		return holdRepair(ctx, r, v.id, "repair-cancel-authority-changed")
	}
	if !partial && v.hash == "" && (v.stageID.inode != "" || v.rawID.inode != "") {
		return holdRepair(ctx, r, v.id, "repair-preview-uncertain")
	}
	if e := repairScratchHeld(ctx, r, v); e != nil {
		if errors.Is(e, errRepairHeld) {
			return holdRepair(ctx, r, v.id, "repair-scratch-held")
		}
		return e
	}
	raw, e := inspectRepairScratch(ctx, r, v.id+".raw", v.rawID, true)
	if e != nil || (!partial && raw.hash != "") {
		return holdRepair(ctx, r, v.id, "repair-raw-uncertain")
	}
	stage, e := inspectRepairScratch(ctx, r, v.stage, v.stageID, false)
	if e != nil || (v.hash != "" && (stage.hash != v.hash || stage.size != v.size || stage.mode != 0640)) || stage.size > v.reserved {
		return holdRepair(ctx, r, v.id, "repair-preview-uncertain")
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	// NULL proof means the name and its recorded identity were both absent.
	values := func(p repairScratchProof) (any, any, any) {
		if p.hash == "" {
			return nil, nil, nil
		}
		return p.hash, p.size, p.mode
	}
	sh, ss, sm := values(stage)
	rh, rs, _ := values(raw)
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_cancel_cleanup',cancel_stage_sha256=?,cancel_stage_size=?,cancel_stage_mode=?,cancel_raw_sha256=?,cancel_raw_size=? WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND held_reason IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL`, sh, ss, sm, rh, rs, v.id))
	})
	if e != nil {
		return e
	}
	defer func() {
		if result != nil {
			checkCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			current, check := loadRepair(checkCtx, r.catalogue, v.id)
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
		return holdRepair(ctx, r, v.id, "repair-cancel-authority-changed")
	}
	if e := repairScratchHeld(ctx, r, v); e != nil {
		if errors.Is(e, errRepairHeld) {
			return holdRepair(ctx, r, v.id, "repair-scratch-held")
		}
		return e
	}
	var stage, raw repairScratchProof
	e := r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT coalesce(cancel_stage_sha256,''),coalesce(cancel_stage_size,0),coalesce(cancel_stage_mode,0),coalesce(cancel_raw_sha256,''),coalesce(cancel_raw_size,0) FROM intents WHERE txn_id=? AND kind='repair' AND phase='repair_cancel_cleanup' AND held_reason IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL`, v.id).Scan(&stage.hash, &stage.size, &stage.mode, &raw.hash, &raw.size)
	})
	if e != nil {
		return e
	}
	raw.mode = 0600
	type scratch struct {
		name  string
		id    intentIdentity
		proof repairScratchProof
		raw   bool
	}
	files := []scratch{{v.stage, v.stageID, stage, false}, {v.id + ".raw", v.rawID, raw, true}}
	// Validate all remaining evidence before unlinking either name. A definite
	// absence after durable cancellation is allowed; a foreign name never is.
	check := func(s scratch) (bool, error) {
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
		h, e := digestIntentFileBounded(ctx, f, limit)
		if e != nil || h != s.proof.hash {
			return false, errRepairHeld
		}
		return true, nil
	}
	for _, s := range files {
		if _, e = check(s); e != nil {
			return holdRepair(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
	}
	for _, s := range files {
		present, e := check(s)
		if e != nil {
			return holdRepair(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
		if !present {
			continue
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if e = unix.Unlinkat(int(r.staging.Fd()), s.name, 0); e != nil {
			return holdRepair(ctx, r, v.id, "repair-cancel-unlink-failed")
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
			return holdRepair(ctx, r, v.id, "repair-cancel-evidence-changed")
		}
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='repair' AND phase='repair_cancel_cleanup' AND held_reason IS NULL AND approved_sha256 IS NULL`, v.id))
	})
}
