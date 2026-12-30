package podcairn

import (
	"context"
	"database/sql"
	"time"
)

// An observation is fresh for seven days, or for as long as a full round of the
// scheduled verification needs, see freshnessFor. Acquisition-time digest
// provenance is retained even when unchecked/stale.
const verificationFreshness = 7 * 24 * time.Hour

type archiveStatus struct {
	Total, Owned, Eligible, SelectionSkipped, Verified, Unchecked, Stale, Pending, Missing, Damaged, Unreadable, Ambiguous, Held, Skipped                         int
	Preview, RepairPending, CleanupPending, IntentHeld, Conflicts, DamagedEntries, UnknownPaths, Protected, CompanionRetained, CompanionIncomplete, CompanionGone int
	Downloading                                                                                                                                                   int // recordings being acquired right now
	NoteImagesMissing                                                                                                                                             int // show-note pictures the publisher no longer delivers
	CompanionPending                                                                                                                                              int // declared, not yet tried or in progress
	CompanionVerified, CompanionUnchecked, CompanionStale, CompanionDamaged, CompanionFiles, CompanionUnpaired                                                    int
	Choices, ChangedAudio                                                                                                                                         int // replaced audio and restored credentials to decide on
	Bytes                                                                                                                                                         int64
	LastVerification, OldestKnownObservation                                                                                                                      time.Time
	Known                                                                                                                                                         knownCounts   // acknowledged by the operator, and still counted above
	Fresh                                                                                                                                                         time.Duration // how old an observation may be
	Health, CoverStatus                                                                                                                                           string
}

// The same exclusive bucket expression drives detail and aggregate status.
// No per-render filesystem probe or hashing. Intent status is orthogonal.
func integrityBucket() string {
	return `CASE
 WHEN e.phase='archived' AND e.verification_status='missing' THEN 'Missing'
 WHEN e.phase='archived' AND e.verification_status='mismatch' THEN 'Damaged'
 WHEN e.phase='archived' AND e.verification_status='unreadable' THEN 'Unreadable'
 WHEN e.phase='archived' AND e.verification_status IN ('ambiguous','unstable') THEN 'Ambiguous'
 WHEN e.phase='held' OR e.error_code IS NOT NULL OR (p.held_reason IS NOT NULL AND p.held_reason!='ancillary-fetch') OR (e.phase!='archived' AND NOT ` + locatorEligibilitySQL("e", "p") + `) OR (i.held_reason IS NOT NULL AND i.held_reason NOT IN ` + mediaProtectionStatesSQL + `) OR (e.phase='archived' AND (e.final_sha256 IS NULL OR e.verification_status IN ('unbaselined','observed_baseline','unsupported'))) THEN 'Held'
 WHEN e.phase='skipped' THEN 'Skipped'
 WHEN e.phase='pending' AND (e.locator_source_generation IS NULL OR e.locator_source_generation!=p.source_generation) THEN 'Held'
 WHEN e.phase!='archived' THEN 'Pending'
 WHEN e.verification_status!='verified' OR e.checked_at IS NULL THEN 'Unchecked'
 WHEN e.checked_at<? OR e.checked_at>? THEN 'Stale'
 ELSE 'Verified' END`
}

const integrityFrom = ` FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN intents i ON i.episode_id=e.episode_id WHERE e.podcast_id=?`

func readArchiveStatus(ctx context.Context, conn *sql.Conn, id string, now time.Time, privacyHeld bool, fresh time.Duration) (archiveStatus, error) {
	a := archiveStatus{Fresh: fresh}
	cutoff := catalogueDeadline(now.Add(-fresh))
	until := now.UnixMilli()
	var last, audioOldest, companionOldest, coverOldest sql.NullInt64
	rows, e := conn.QueryContext(ctx, `SELECT bucket,count(*),coalesce(sum(owned),0),coalesce(sum(eligible),0),coalesce(sum(bytes),0),max(checked_at),min(CASE WHEN owned AND checked_at<=? THEN checked_at END),
 coalesce(sum(work='repair_preview'),0),coalesce(sum(work IN ('repair_approved','repair_exchanged')),0),coalesce(sum(work IN ('published_cleanup','repair_cancel_cleanup','repair_abandon_cleanup')),0),coalesce(sum(held),0),coalesce(sum(downloading),0)
 FROM (SELECT `+integrityBucket()+` AS bucket,e.phase='archived' AS owned,e.phase!='skipped' AS eligible,CASE WHEN e.phase='archived' THEN coalesce(e.final_size,0) ELSE 0 END AS bytes,e.checked_at AS checked_at,i.phase AS work,
 i.held_reason IS NOT NULL AND i.held_reason NOT IN `+mediaProtectionStatesSQL+` AS held,
 i.kind='acquire' AND (i.held_reason IS NULL OR i.held_reason IN `+mediaProtectionStatesSQL+`) AS downloading`+integrityFrom+`) GROUP BY bucket`, until, cutoff, until, id)
	if e != nil {
		return a, e
	}
	defer rows.Close()
	for rows.Next() {
		var bucket string
		var n, owned, eligible int
		var size int64
		var checked, oldest sql.NullInt64
		var preview, repairs, cleanups, held, downloading int
		if e = rows.Scan(&bucket, &n, &owned, &eligible, &size, &checked, &oldest, &preview, &repairs, &cleanups, &held, &downloading); e != nil {
			return a, e
		}
		if checked.Valid && (!last.Valid || checked.Int64 > last.Int64) {
			last = checked
		}
		if oldest.Valid && (!audioOldest.Valid || oldest.Int64 < audioOldest.Int64) {
			audioOldest = oldest
		}
		a.Preview += preview
		a.RepairPending += repairs
		a.CleanupPending += cleanups
		a.IntentHeld += held
		a.Downloading += downloading
		a.Total += n
		a.Eligible += eligible
		a.SelectionSkipped += n - eligible
		a.Owned += owned
		a.Bytes += size
		switch bucket {
		case "Missing":
			a.Missing = n
		case "Damaged":
			a.Damaged = n
		case "Unreadable":
			a.Unreadable = n
		case "Ambiguous":
			a.Ambiguous = n
		case "Held":
			a.Held = n
		case "Skipped":
			a.Skipped = n
		case "Pending":
			a.Pending = n
		case "Unchecked":
			a.Unchecked = n
		case "Stale":
			a.Stale = n
		case "Verified":
			a.Verified = n
		default:
			return a, errCatalogue
		}
	}
	if e = rows.Err(); e != nil {
		return a, e
	}
	if e = rows.Close(); e != nil {
		return a, e
	}
	a.LastVerification = catalogueTime(last)
	known, e := readKnownProblems(ctx, conn, id, now)
	if e != nil {
		return a, e
	}
	a.Known = known.counts()
	if e = conn.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM audio_changes INDEXED BY audio_change_open WHERE podcast_id=?1 AND state='open') FROM (`+waitingDecisionsSQL+`) WHERE podcast_id=?1`, id).Scan(&a.Choices, &a.ChangedAudio); e != nil {
		return a, e
	}
	e = conn.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN reason='`+damagedEntryReason+`' THEN 1 END) FROM observations WHERE podcast_id=? AND kind IN ('conflict','unresolved')`, id).Scan(&a.Conflicts, &a.DamagedEntries)
	if e != nil {
		return a, e
	}

	var compact int
	if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM identity_overflow WHERE podcast_id=?`, id).Scan(&compact); e != nil {
		return a, e
	}
	a.Conflicts += compact
	// Every asset is read once, with its file and its latest observation. Each
	// retained asset has at most one observation: the catalogue checks exclude
	// inline verifications for file assets, and file observations require a file
	// row. All joined tables have an asset_id primary key.
	if e = conn.QueryRowContext(ctx, `SELECT coalesce(sum(kept),0),coalesce(sum(waiting),0),coalesce(sum(NOT kept AND NOT waiting AND NOT missing AND NOT settled),0)+(SELECT count(*) FROM companion_limits WHERE podcast_id=?3),coalesce(sum(gone AND NOT settled),0),coalesce(sum(missing AND failures>0),0),coalesce(sum(file),0),
 coalesce(sum(kept AND status!='verified'),0),coalesce(sum(kept AND status IS NULL),0),coalesce(sum(kept AND status='verified' AND (checked_at<?1 OR checked_at>?2)),0),coalesce(sum(kept AND status='verified' AND checked_at>=?1 AND checked_at<=?2),0),min(CASE WHEN kept AND checked_at<=?2 THEN checked_at END)
 FROM (SELECT a.state='retained' AS kept,a.state='pending' AND a.failures=0 AND NOT `+missingNoteImageSQL("a")+` AS waiting,`+missingNoteImageSQL("a")+` AS missing,a.state='pending' AND a.failures>0 AND a.kind!='note-image' AND `+goneAnswerSQL("?3", problemExtra, "a.asset_id", "a.failure_state")+` AS gone,a.asset_id IN `+settledExtrasSQL("?3")+` AS settled,a.failures,c.asset_id IS NOT NULL AS file,coalesce(v.status,f.status) AS status,coalesce(v.checked_at,f.checked_at) AS checked_at FROM companion_assets a LEFT JOIN companion_files c ON c.asset_id=a.asset_id LEFT JOIN companion_verifications v ON v.asset_id=a.asset_id LEFT JOIN companion_file_observations f ON f.asset_id=a.asset_id WHERE a.podcast_id=?3)`, cutoff, until, id).Scan(&a.CompanionRetained, &a.CompanionPending, &a.CompanionIncomplete, &a.CompanionGone, &a.NoteImagesMissing, &a.CompanionFiles, &a.CompanionDamaged, &a.CompanionUnchecked, &a.CompanionStale, &a.CompanionVerified, &companionOldest); e != nil {
		return a, e
	}
	a.CompanionIncomplete += a.CompanionDamaged

	var failed, gone int
	if e = conn.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN d.failures>0 AND `+goneAnswerSQL("?1", problemExtra, "d.declaration_id", "d.failure_state")+` THEN 1 END) FROM companion_declarations d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.podcast_id=?1 AND d.current_id IS NOT NULL AND d.retry_at>0 AND d.kind!='note-image' AND d.source_generation=p.source_generation AND d.generation=p.generation`, id).Scan(&failed, &gone); e != nil {
		return a, e
	}
	a.CompanionIncomplete += failed
	a.CompanionGone += gone

	var omitted int
	if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM companion_overflow WHERE podcast_id=?`, id).Scan(&omitted); e != nil {
		return a, e
	}
	a.CompanionIncomplete += omitted

	unmatched, e := unmatchedWavPackCorrections(ctx, conn, id)
	if e != nil {
		return a, e
	}
	a.CompanionUnpaired = unmatched
	a.CompanionIncomplete += unmatched

	var pending, restoredFiles int
	if e = conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM companion_file_intents WHERE podcast_id=?1 AND restored=0),(SELECT count(*) FROM companion_file_intents WHERE podcast_id=?1 AND restored=1)`, id).Scan(&pending, &restoredFiles); e != nil {
		return a, e
	}
	// A file being received is ordinary progress; only one restored from a
	// backup needs review.
	a.CompanionPending = max(a.CompanionPending, pending)
	a.CompanionIncomplete += restoredFiles
	a.IntentHeld += restoredFiles

	var repairs int
	if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM companion_file_repairs WHERE podcast_id=?`, id).Scan(&repairs); e != nil {
		return a, e
	}
	a.CompanionIncomplete += repairs
	a.IntentHeld += repairs

	if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=? AND e.phase='archived' AND `+undeliveredOriginalSQL, id).Scan(&a.Protected); e != nil {
		return a, e
	}
	var promotions, restored int
	if e = conn.QueryRowContext(ctx, `SELECT coalesce(sum(pr.restored=0),0),coalesce(sum(pr.restored=1),0) FROM protected_promotions pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?`, id).Scan(&promotions, &restored); e != nil {
		return a, e
	}
	a.CleanupPending += promotions
	a.IntentHeld += restored

	e = conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM path_claims WHERE podcast_id=? AND reason IN ('unknown','ambiguous'))+(SELECT count(*) FROM path_aliases WHERE podcast_id=? AND reason='nonportable-name')`, id, id).Scan(&a.UnknownPaths)
	if e != nil {
		return a, e
	}
	if e = conn.QueryRowContext(ctx, `SELECT coalesce((SELECT CASE
 WHEN verification_status!='verified' THEN verification_status
 WHEN checked_at IS NULL THEN 'unchecked'
 WHEN checked_at>? THEN 'future'
 WHEN checked_at<? THEN 'stale'
 ELSE 'verified' END FROM artwork_evidence WHERE podcast_id=?3),''),(SELECT min(checked_at) FROM artwork_evidence WHERE podcast_id=?3 AND checked_at<=?1)`, until, cutoff, id).Scan(&a.CoverStatus, &coverOldest); e != nil {
		return a, e
	}
	for _, v := range []sql.NullInt64{audioOldest, companionOldest, coverOldest} {
		if v.Valid {
			at := catalogueTime(v)
			if a.OldestKnownObservation.IsZero() || at.Before(a.OldestKnownObservation) {
				a.OldestKnownObservation = at
			}
		}
	}
	coverUnchecked := a.CoverStatus == "unchecked"
	coverStale := a.CoverStatus == "stale" || a.CoverStatus == "future"
	coverFault := a.CoverStatus != "" && a.CoverStatus != "verified" && !coverUnchecked && !coverStale
	a.Health = "Unchecked"
	if privacyHeld || coverFault || a.Held+a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.Conflicts+a.UnknownPaths+a.IntentHeld+a.RepairPending+a.CleanupPending+a.CompanionIncomplete > 0 {
		a.Health = "Degraded"
	} else if a.Pending+a.CompanionPending > 0 {
		a.Health = "In progress"
	} else if a.Owned > 0 && a.Verified == a.Owned && a.Preview == 0 && a.CompanionUnchecked == 0 && a.CompanionStale == 0 && !coverUnchecked && !coverStale {
		a.Health = "Healthy"
	} else if a.Stale+a.CompanionStale > 0 || coverStale {
		a.Health = "Stale"
	}
	return a, nil
}

// FreshDays is the age in days from which a verification is due again.
func (a archiveStatus) FreshDays() int { return int(a.Fresh / (24 * time.Hour)) }

// working reports recorded work that changes the status without the owner.
func (s *archiveStatus) working() bool {
	return s.Downloading > 0 || s.Pending > 0 || s.CompanionPending > 0 || s.RepairPending > 0 || s.CleanupPending > 0
}
