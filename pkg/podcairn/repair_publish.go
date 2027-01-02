package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Classify the two exact names from persisted physical identities, not from
// equal bytes alone. Caller closes both descriptors on every return path.
// "cleaned" is usable only in published_cleanup after durable history.
// "unreadable" is "pre" with a file in the way that the disk can't read.
func inspectRepairTopology(ctx context.Context, r *archiveRoots, d *os.File, v repairIntent) (string, *intentFile, *intentFile, error) {
	s, e := inspectIntentFile(r.staging, v.stage)
	if e != nil {
		return "", nil, nil, e
	}
	f, e := inspectIntentFile(d, v.final)
	if e != nil {
		return "", s, nil, e
	}
	if e = checkFinalNames(ctx, d, v.final, f != nil); e != nil {
		return "", s, f, e
	}
	if e = recheckRepairDir(ctx, r, v); e != nil {
		return "", s, f, e
	}
	// Retain the pre-hash metadata and re-open each exact name afterwards.
	// An equal digest at a replaced name is not the recorded inode.
	var ss, fs unix.Stat_t
	if s != nil && unix.Fstat(int(s.file.Fd()), &ss) != nil || f != nil && unix.Fstat(int(f.file.Fd()), &fs) != nil {
		return "", s, f, errRepairHeld
	}
	stable := func(parent *os.File, name string, a *intentFile, before unix.Stat_t) bool {
		b, err := inspectIntentFile(parent, name)
		defer b.close()
		if err != nil {
			return false
		}
		if a == nil {
			return b == nil
		}
		var after unix.Stat_t
		return b.matches(a.id) && unix.Fstat(int(b.file.Fd()), &after) == nil && statStable(before, after)
	}
	proved := func(state string) (string, *intentFile, *intentFile, error) {
		if ctx.Err() != nil || !stable(r.staging, v.stage, s, ss) || !stable(d, v.final, f, fs) || recheckRepairDir(ctx, r, v) != nil {
			return "", s, f, errRepairHeld
		}
		return state, s, f, nil
	}
	candidate := func(a *intentFile, links uint64) bool {
		return validRepairFile(ctx, a, v.stageID, v.hash, v.size, links, r.permissions.fileMode(v.protected))
	}
	damaged := func(a *intentFile) bool {
		return validRepairFile(ctx, a, v.old, v.oldHash, v.oldSize, 1, r.permissions.fileMode(v.protected))
	}
	// The approved unreadable file is either in its place or set aside. Without
	// one, what lies in the recovery folder is none of this repair's business.
	kept := true
	if v.aside.set() {
		if kept, e = v.aside.kept(r, v.id); e != nil {
			return "", s, f, errRepairHeld
		}
	}
	unreadable := !repairDamaged(v.mode) && !kept && v.aside.inPlace(f) && f.mode == r.permissions.fileMode(v.protected)
	if !repairDamaged(v.mode) {
		if f == nil && kept && candidate(s, 1) {
			return proved("pre")
		}
		if kept && candidate(f, 2) && candidate(s, 2) {
			return proved("post")
		}
		if unreadable && diskRefuses(ctx, f) && candidate(s, 1) {
			return proved("unreadable")
		}
	} else if repairDamaged(v.mode) {
		if v.old == v.stageID || v.old.inode == "" {
			return "", s, f, errRepairHeld
		}
		if candidate(s, 1) && damaged(f) {
			return proved("pre")
		}
		if candidate(f, 1) && damaged(s) {
			return proved("post")
		}
	}
	if v.phase == "repair_abandon_cleanup" && s == nil && ((!repairDamaged(v.mode) && (f == nil && kept || unreadable)) || (repairDamaged(v.mode) && damaged(f))) {
		return proved("abandoned")
	}
	discarded := v.mode == "missing-exact" && v.phase == "published_cleanup"
	if s == nil && (kept || discarded) && candidate(f, 1) {
		return proved("cleaned")
	}
	return "", s, f, errRepairHeld
}

// Exact repairs retain acquisition provenance; replacements retain the old
// provenance in immutable history and record the new qualified baseline. Publication
// and immutable history become durable together before removing scratch.
func commitExactRepair(ctx context.Context, r *archiveRoots, v repairIntent) error {
	rid, e := randomName("")
	if e != nil {
		return e
	}
	var oldHash, oldSize any
	if repairDamaged(v.mode) {
		oldHash, oldSize = v.oldHash, v.oldSize
	}
	mode, outcome, newOrigin := "exact", "restored", v.origin
	if repairReplacement(v.mode) {
		mode, outcome, newOrigin = "replacement", "replaced", "approved_replacement"
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status='verified',checked_at=?,final_scan=CASE WHEN final_sha256=? THEN final_scan END,final_duration=CASE WHEN final_sha256=? THEN final_duration END,final_sha256=?,final_size=?,hash_origin=? WHERE episode_id=? AND phase='archived' AND final_sha256=? AND final_size=? AND hash_origin=?`, time.Now().UnixMilli(), v.hash, v.hash, v.hash, v.size, newOrigin, v.episode, v.expected, v.expectedSize, v.origin)); e != nil {
			return e
		}
		if v.hash != v.expected {
			if e := forgetAssessment(ctx, tx, v.episode); e != nil {
				return e
			}
			if e := forgetDeliveryCopy(ctx, tx, v.episode); e != nil {
				return e
			}
			if e := forgetOtherReceipts(ctx, tx, v.episode); e != nil {
				return e
			}
		}
		if repairReplacement(v.mode) && v.sourceKind == "upstream" {
			if _, e := tx.ExecContext(ctx, `DELETE FROM archived_alternate_sources WHERE episode_id=?`, v.episode); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `INSERT INTO archived_alternate_sources(episode_id,locator,source_generation) SELECT ?,locator,source_generation FROM repair_alternate_sources WHERE txn_id=?`, v.episode, v.id); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO repair_history(repair_id,txn_id,episode_id,mode,previous_sha256,previous_origin,previous_size,candidate_sha256,candidate_size,source_kind,private_source_ref,damaged_sha256,damaged_size,outcome,completed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, rid, v.id, v.episode, mode, v.expected, v.origin, v.expectedSize, v.hash, v.size, v.sourceKind, v.sourceRef, oldHash, oldSize, outcome, time.Now().UnixMilli()); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='published_cleanup',final_mount=?,final_device=?,final_inode=? WHERE txn_id=? AND kind='repair' AND phase=? AND held_reason IS NULL`, v.stageID.mount, v.stageID.device, v.stageID.inode, v.id, v.phase))
	})
}

func verifyRepairHistory(ctx context.Context, c *catalogue, v repairIntent) error {
	mode, outcome := "exact", "restored"
	if repairReplacement(v.mode) {
		mode, outcome = "replacement", "replaced"
	}
	return c.read(ctx, func(conn *sql.Conn) error {
		var valid bool
		e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN repair_history h ON h.txn_id=i.txn_id AND h.episode_id=i.episode_id WHERE i.txn_id=? AND i.kind='repair' AND i.phase='published_cleanup' AND i.held_reason IS NULL AND i.final_mount=i.stage_mount AND i.final_device=i.stage_device AND i.final_inode=i.stage_inode AND h.mode=? AND h.previous_sha256=i.expected_old_sha256 AND h.previous_size=i.expected_old_size AND h.previous_origin=? AND h.candidate_sha256=i.approved_sha256 AND h.candidate_size=i.prepared_size AND h.source_kind=i.repair_source_kind AND h.private_source_ref=i.repair_source_ref AND h.damaged_sha256 IS i.damaged_sha256 AND h.damaged_size IS i.damaged_size AND h.outcome=?)`, v.id, mode, v.origin, outcome).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return errRepairHeld
		}
		return nil
	})
}

// Recover only proven pre/post topology. The approved phase is the start
// boundary: preview expiry is irrelevant here. In exchange mode the old
// inode stays at the private stage name until durable history and final proof.
func finishExactRepair(ctx context.Context, r *archiveRoots, id string, qualify exchangeQualification, fault acquisitionFault) error {
	v, e := loadRepair(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if v.hold != "" {
		return errRepairHeld
	}
	hold := func(reason string) error { return holdRepair(ctx, r, id, reason) }
	damaged := repairDamaged(v.mode)
	if !repairRawAbsent(r, v) || !validRepairCandidate(v) || v.stage != id+".mp3" || v.approved != v.hash || v.fingerprint != v.token || v.token == "" || (v.phase != "repair_approved" && v.phase != "published_cleanup" && v.phase != "repair_abandon_cleanup" && !(damaged && v.phase == "repair_exchanged")) {
		return hold("repair-evidence-invalid")
	}

	d, _, e := repairOwnedDir(ctx, r, v.folder, v.podcast, v.protected, v.parent)
	if e != nil {
		return hold("repair-parent-changed")
	}
	defer d.Close()

	topology := func() (string, error) {
		state, s, f, e := inspectRepairTopology(ctx, r, d, v)
		s.close()
		f.close()
		return state, e
	}
	require := func(want string) bool { state, e := topology(); return e == nil && state == want && ctx.Err() == nil }
	state, e := topology()
	if e != nil {
		return hold("repair-topology-uncertain")
	}
	stale := v.source != v.currentSource || v.generation != v.currentGeneration
	abandoning := v.phase == "repair_abandon_cleanup" || (v.phase == "repair_approved" && (state == "pre" || state == "unreadable") && stale)
	if e = repairBaselineFor(ctx, r.catalogue, v, state == "post" || state == "cleaned" || abandoning); e != nil {
		if errors.Is(e, errRepairHeld) {
			return hold("repair-baseline-changed")
		}
		return e
	}
	// An obsolete approval must not authorize a new publication. With exact
	// pre-publication topology, journal abandonment of the private candidate
	// instead. Preserve approval and old baseline until durable cleanup.
	if abandoning {
		if v.phase != "repair_abandon_cleanup" {
			if e = v.aside.settle(r, d, id, fault); e != nil {
				if errors.Is(e, errRepairHeld) {
					return hold("repair-prelink-changed")
				}
				return e
			}
			if !require(state) {
				return hold("repair-prelink-changed")
			}
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_abandon_cleanup' WHERE txn_id=? AND kind='repair' AND phase='repair_approved' AND held_reason IS NULL`, id))
			}); e != nil {
				return e
			}
			v.phase = "repair_abandon_cleanup"
		}
		if e = tripAcquisition(fault, "after-repair-abandon-decision"); e != nil {
			return e
		}
		state, e = topology()
		if e != nil || (state != "pre" && state != "unreadable" && state != "abandoned") {
			return hold("repair-cleanup-uncertain")
		}
		if state != "abandoned" {
			if !require(state) {
				return hold("repair-precleanup-changed")
			}
			if e = unix.Unlinkat(int(r.staging.Fd()), v.stage, 0); e != nil {
				return hold("repair-cleanup-failed")
			}
		}
		if e = tripAcquisition(fault, "after-repair-abandon-unlink"); e != nil {
			return e
		}
		if e = r.staging.Sync(); e != nil {
			return e
		}
		if !require("abandoned") {
			return hold("repair-cleanup-uncertain")
		}
		v.aside.logKept(r, id)
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := forgetOtherReceipts(ctx, tx, v.episode); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='repair' AND phase='repair_abandon_cleanup' AND held_reason IS NULL`, id))
		})
	}
	if damaged && (state == "pre") && (qualify == nil || qualify(r.staging, d) != nil) {
		return hold("repair-exchange-unqualified")
	}
	if v.phase == "repair_approved" {
		if state == "unreadable" {
			if e = tripAcquisition(fault, "before-repair-aside"); e != nil {
				return e
			}
			if !require("unreadable") || v.aside.setAside(ctx, r, d, v.final, id) != nil {
				return hold("repair-prelink-changed")
			}
			if e = tripAcquisition(fault, "after-repair-aside"); e != nil {
				return e
			}
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET repair_authority=? WHERE txn_id=? AND kind='repair' AND phase='repair_approved' AND held_reason IS NULL`, v.authority+v.aside.String(), id))
			}); e != nil {
				return e
			}
			if e = tripAcquisition(fault, "after-repair-aside-record"); e != nil {
				return e
			}
			state = "pre"
		}
		// An earlier start can have ended between the move and its sync.
		if e = v.aside.syncAside(r, d, id, fault); e != nil {
			if errors.Is(e, errRepairHeld) {
				return hold("repair-prelink-changed")
			}
			return e
		}
		if state == "pre" {
			if damaged {
				// Both files and directories are synced again on recovery, immediately
				// before the atomic exchange. An uncertain syscall is never retried
				// within this attempt; persist a hold and keep both names.
				pre, s, f, e := inspectRepairTopology(ctx, r, d, v)
				if e != nil || pre != "pre" {
					s.close()
					f.close()
					return hold("repair-preexchange-changed")
				}
				e = errors.Join(s.file.Sync(), f.file.Sync(), r.staging.Sync(), d.Sync())
				s.close()
				f.close()
				if e != nil {
					return e
				}
				if e = tripAcquisition(fault, "before-repair-exchange"); e != nil {
					return e
				}
				if !require("pre") {
					return hold("repair-preexchange-changed")
				}
				if e = unix.Renameat2(int(r.staging.Fd()), v.stage, int(d.Fd()), v.final, unix.RENAME_EXCHANGE); e != nil {
					return hold("repair-exchange-failed")
				}
				if e = tripAcquisition(fault, "after-repair-exchange"); e != nil {
					return e
				}
			} else {
				if e = tripAcquisition(fault, "before-repair-link"); e != nil {
					return e
				}
				if !require("pre") {
					return hold("repair-prelink-changed")
				}
				if e = unix.Linkat(int(r.staging.Fd()), v.stage, int(d.Fd()), v.final, 0); e != nil {
					return hold("repair-link-failed")
				}
				if e = tripAcquisition(fault, "after-repair-link"); e != nil {
					return e
				}
			}
		} else if state != "post" {
			return hold("repair-approved-topology-uncertain")
		}
		if !require("post") {
			return hold("repair-postpublication-uncertain")
		}
		if e = tripAcquisition(fault, "before-repair-directory-sync"); e != nil {
			return e
		}
		if e = d.Sync(); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "after-repair-final-directory-sync"); e != nil {
			return e
		}
		if e = r.staging.Sync(); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "after-repair-directory-sync"); e != nil {
			return e
		}
		if damaged {
			if !require("post") {
				return hold("repair-postexchange-changed")
			}
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_exchanged' WHERE txn_id=? AND kind='repair' AND phase='repair_approved' AND held_reason IS NULL`, id))
			}); e != nil {
				return e
			}
			v.phase = "repair_exchanged"
			if e = tripAcquisition(fault, "after-repair-exchanged-commit"); e != nil {
				return e
			}
		}
	}
	if v.phase == "repair_approved" || v.phase == "repair_exchanged" {
		if e = tripAcquisition(fault, "before-repair-history"); e != nil {
			return e
		}
		if !require("post") {
			return hold("repair-precommit-changed")
		}
		if e = commitExactRepair(ctx, r, v); e != nil {
			return e
		}
		v.phase = "published_cleanup"
		if e = tripAcquisition(fault, "after-repair-history"); e != nil {
			return e
		}
	}
	if e = verifyRepairHistory(ctx, r.catalogue, v); e != nil {
		if errors.Is(e, errRepairHeld) {
			return hold("repair-history-mismatch")
		}
		return e
	}
	state, e = topology()
	if e != nil || state != "post" && state != "cleaned" {
		return hold("repair-cleanup-uncertain")
	}
	if state == "post" {
		if e = tripAcquisition(fault, "before-repair-stage-unlink"); e != nil {
			return e
		}
		if !require("post") {
			return hold("repair-precleanup-changed")
		}
		// Post topology proves exactly the owned candidate alias (missing) or
		// superseded old inode (damaged). Never unlink the final name.
		if e = unix.Unlinkat(int(r.staging.Fd()), v.stage, 0); e != nil {
			return hold("repair-cleanup-failed")
		}
		if e = tripAcquisition(fault, "after-repair-stage-unlink"); e != nil {
			return e
		}
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-repair-stage-sync"); e != nil {
		return e
	}
	if !require("cleaned") {
		return hold("repair-final-changed-after-cleanup")
	}
	if v.mode == "missing-exact" {
		if v.aside.discard(r, id) != nil {
			return hold("repair-cleanup-failed")
		}
		if e = tripAcquisition(fault, "after-repair-aside-removal"); e != nil {
			return e
		}
	}
	v.aside.logKept(r, id)
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='repair' AND phase='published_cleanup' AND held_reason IS NULL`, id))
	})
}
