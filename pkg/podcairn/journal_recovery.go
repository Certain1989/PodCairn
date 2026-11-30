package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// A hold prevents ordinary admission, not reinspection. The original intent
// remains the exclusive authority throughout recovery. Only these native
// state-machine diagnostics are replayable; copied identities and unknown
// hold kinds are never treated as authority. A replay runs the same physical
// checks as the first attempt, under the podcast and root writer locks.
func replayableJournalHold(kind, hold string) bool {
	if hold == "" {
		return true
	}
	switch kind {
	case "acquire":
		switch hold {
		case "podcast-held", "folder-name-ambiguous", "folder-unavailable", "occupied-or-conflicting-name", "stage-identity-uncertain", "stage-unreadable", "final-unreadable", "final-name-ambiguous", "raw-scratch-uncertain", "unprepared-final", "unknown-partial", "partial-unlink-failed", "prepared-identity-or-digest-mismatch", "archived-final-missing", "stale-generation", "prepared-stage-missing", "link-failed", "linked-final-uncertain", "cleanup-stage-uncertain", "cleanup-unlink-failed", "reconciliation-incomplete":
			return true
		}
	case "repair":
		switch hold {
		case "repair-preview-invalid", "repair-preview-identity-changed", "repair-cancel-authority-changed", "repair-preview-uncertain", "repair-scratch-held", "repair-raw-uncertain", "repair-cancel-evidence-changed", "repair-cancel-unlink-failed", "repair-raw-evidence-changed", "repair-stage-evidence-changed", "repair-evidence-invalid", "repair-baseline-changed", "repair-parent-changed", "repair-exchange-unqualified", "repair-topology-uncertain", "repair-preexchange-changed", "repair-exchange-failed", "repair-prelink-changed", "repair-link-failed", "repair-approved-topology-uncertain", "repair-postpublication-uncertain", "repair-postexchange-changed", "repair-precommit-changed", "repair-history-mismatch", "repair-cleanup-uncertain", "repair-precleanup-changed", "repair-cleanup-failed", "repair-final-changed-after-cleanup", "reconciliation-incomplete":
			return true
		}
	}
	return false
}

// Reopen only the journal, never ordinary episode admission. An interruption
// after this commit is recoverable: the intent still excludes the episode from
// admission, distribution, verification and conflicting repair/deletion.
func reopenJournal(ctx context.Context, c *catalogue, v acquisitionIntent) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if v.kind == "repair" && v.phase == "repair_preview" {
			var ready bool
			var reserved int64
			if e := tx.QueryRowContext(ctx, `SELECT coalesce(prepared_sha256 IS NOT NULL AND julianday(preview_expires_at)>julianday('now'),0),reserved_bytes FROM intents WHERE txn_id=?`, v.id).Scan(&ready, &reserved); e != nil {
				return e
			}
			if ready {
				var count int
				var total int64
				if e := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(reserved_bytes),0) FROM intents WHERE kind='repair' AND held_reason IS NULL`).Scan(&count, &total); e != nil {
					return e
				}
				if count >= 2 || total > maxPassBytes-reserved {
					return errBudget
				}
			}
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason=NULL WHERE txn_id=? AND kind=? AND phase=? AND held_reason=?`, v.id, v.kind, v.phase, v.hold)); e != nil {
			return e
		}
		if v.kind != "acquire" {
			return nil
		}
		phase := v.phase
		if phase == "published_cleanup" {
			phase = "archived"
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase=?,error_code=NULL WHERE episode_id=? AND phase IN ('held',?) AND error_code=?`, phase, v.episode, phase, v.hold))
	})
}

// Caller serializes against live operations for this podcast. Startup has
// exclusive writer ownership. Periodic callers take its lock before entry.
func reconcileJournal(ctx context.Context, r *archiveRoots, id string) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if v.kind != "repair" {
		if _, e = acquisitionRecoveryPhase(v.kind, v.phase); e != nil {
			return e
		}
	}
	if v.hold != "" {
		// Pre-v4 behavior stays compatible with the released catalogue.
		if r.catalogue.version < 4 || !replayableJournalHold(v.kind, v.hold) {
			return nil
		}
		if v.kind == "acquire" && v.podcastHold != "" {
			if v.podcastHold != "folder-alias" && v.podcastHold != "folder-unavailable" {
				return nil
			}
			if e = inventoryPodcastClaims(ctx, r, v.podcast); e != nil {
				return e
			}
			v, e = loadAcquisitionIntent(ctx, r.catalogue, id)
			if e != nil || v.podcastHold != "" {
				return e
			}
		}
		// A contradictory error belonging to another operation is not ours.
		if v.kind == "acquire" {
			var code string
			if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT coalesce(error_code,'') FROM episodes WHERE episode_id=?`, v.episode).Scan(&code)
			}); e != nil {
				return e
			}
			if code != v.hold {
				return nil
			}
		}
		if e = reopenJournal(ctx, r.catalogue, v); e != nil {
			if errors.Is(e, errBudget) {
				return nil
			} // valid preview waits for a slot or expiry
			return e
		}
	}
	if v.kind == "repair" {
		e = recoverRepair(ctx, r, id)
	} else {
		e = finishAcquisition(ctx, r, id, nil)
	}
	if e == nil {
		return nil
	}
	if errors.Is(e, errCatalogueUncertain) || r.catalogue.recoveryRequired() {
		return e
	}
	// If the normal engine durably recorded a contradiction, the next pass
	// can revisit it. A sync failure, cancellation or other operational error
	// without a recorded hold must not require a process-wide shutdown if
	// the catalogue can still record the unresolved journal.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	current, check := loadAcquisitionIntent(checkCtx, r.catalogue, id)
	if errors.Is(check, sql.ErrNoRows) {
		return nil
	}
	if check != nil {
		return check
	}
	if current.hold != "" {
		return nil
	}
	if r.catalogue.version < 4 {
		return e
	}
	if current.kind == "repair" {
		check = holdRepair(checkCtx, r, id, "reconciliation-incomplete")
		if errors.Is(check, errRepairHeld) {
			return nil
		}
	} else {
		check = holdAcquisition(checkCtx, r.catalogue, current, "reconciliation-incomplete")
		if errors.Is(check, errAcquisitionHeld) {
			return nil
		}
	}
	return check
}

// Recheck at most one unresolved journal per ordinary poll, independently of
// feed eligibility and pauses. A persistent obstruction cannot block later
// journals. Do not recover a live unexpired preview on each poll.
func (s *legacyScheduler) retryHeldJournal(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.version < 4 || r.catalogue.recoveryRequired() {
		return
	}
	var id, podcast string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT i.txn_id,e.podcast_id FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.held_reason IS NOT NULL AND i.held_reason!='restored-identity-unverified' AND i.held_reason NOT IN `+mediaProtectionStatesSQL+` ORDER BY i.txn_id<=?,i.txn_id LIMIT 1`, s.journalRecoveryCursor).Scan(&id, &podcast)
	})
	if e != nil {
		return
	}
	s.journalRecoveryCursor = id
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return
	}
	defer unlock()
	if e = reconcileJournal(ctx, r, id); e != nil {
		slog.Warn("journal recheck incomplete", "reason", failureReason(e), "podcast", publicID(podcast))
	}
}

// A normal worker failure is not proof that SQLite is corrupt. If the
// handle is healthy, persist the exact unresolved operation for a later
// bounded recheck. Do not retry an uncertain syscall in the failing worker.
func markOperationalJournal(ctx context.Context, r *archiveRoots, id string) bool {
	if r.catalogue.version < 4 || r.catalogue.recoveryRequired() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if errors.Is(e, sql.ErrNoRows) || (e == nil && v.hold != "") {
		return true
	}
	if e != nil {
		return false
	}
	if v.kind == "repair" {
		return errors.Is(holdRepair(ctx, r, id, "reconciliation-incomplete"), errRepairHeld)
	}
	return errors.Is(holdAcquisition(ctx, r.catalogue, v, "reconciliation-incomplete"), errAcquisitionHeld)
}
