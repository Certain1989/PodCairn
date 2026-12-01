package podcairn

import (
	"context"
	"database/sql"
	"time"
)

// Only observations made in the previous seven days qualify as fresh.
// Acquisition-time digest provenance is retained even when unchecked/stale.
const verificationFreshness = 7 * 24 * time.Hour

type archiveStatus struct {
	Total, Owned, Eligible, SelectionSkipped, Verified, Unchecked, Stale, Pending, Missing, Damaged, Unreadable, Ambiguous, Held, Skipped int
	Preview, RepairPending, CleanupPending, IntentHeld, Conflicts, UnknownPaths, Protected, CompanionRetained, CompanionIncomplete        int
	CompanionVerified, CompanionUnchecked, CompanionStale, CompanionDamaged, CompanionFiles, CompanionUnpaired                            int
	Bytes                                                                                                                                 int64
	LastVerification                                                                                                                      time.Time
	Health                                                                                                                                string
}

// The same exclusive bucket expression drives detail and aggregate status.
// No per-render filesystem probe or hashing. Intent status is orthogonal.
func integrityBucket(version int) string {
	return `CASE
 WHEN e.phase='archived' AND e.verification_status='missing' THEN 'Missing'
 WHEN e.phase='archived' AND e.verification_status='mismatch' THEN 'Damaged'
 WHEN e.phase='archived' AND e.verification_status='unreadable' THEN 'Unreadable'
 WHEN e.phase='archived' AND e.verification_status IN ('ambiguous','unstable') THEN 'Ambiguous'
 WHEN e.phase='held' OR e.error_code IS NOT NULL OR p.held_reason IS NOT NULL OR ((SELECT user_version FROM pragma_user_version)<4 AND (p.metadata_history_unknown!=0 OR p.index_history_unknown!=0)) OR (e.phase!='archived' AND NOT ` + locatorEligibilitySQL(version, "e", "p") + `) OR ((SELECT user_version FROM pragma_user_version)<4 AND e.locator_history_unknown!=0) OR i.held_reason IS NOT NULL OR (e.phase='archived' AND (e.final_sha256 IS NULL OR e.verification_status IN ('unbaselined','observed_baseline','unsupported'))) THEN 'Held'
 WHEN e.phase='skipped' THEN 'Skipped'
 WHEN e.phase='pending' AND (e.locator_source_generation IS NULL OR e.locator_source_generation!=p.source_generation) THEN 'Held'
 WHEN e.phase!='archived' THEN 'Pending'
 WHEN e.verification_status!='verified' OR julianday(e.checked_at) IS NULL THEN 'Unchecked'
 WHEN julianday(e.checked_at)<julianday(?) OR julianday(e.checked_at)>julianday(?) THEN 'Stale'
 ELSE 'Verified' END`
}

const integrityFrom = ` FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN intents i ON i.episode_id=e.episode_id WHERE e.podcast_id=?`

func readArchiveStatus(ctx context.Context, conn *sql.Conn, id string, now time.Time, privacyHeld bool) (archiveStatus, error) {
	var a archiveStatus
	cutoff := now.Add(-verificationFreshness).UTC().Format(time.RFC3339Nano)
	until := now.UTC().Format(time.RFC3339Nano)
	var version int
	if e := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return a, e
	}
	rows, e := conn.QueryContext(ctx, `SELECT bucket,count(*),coalesce(sum(owned),0),coalesce(sum(eligible),0),coalesce(sum(bytes),0) FROM (SELECT `+integrityBucket(version)+` AS bucket,e.phase='archived' AS owned,e.phase!='skipped' AS eligible,CASE WHEN e.phase='archived' THEN coalesce(e.final_size,0) ELSE 0 END AS bytes`+integrityFrom+`) GROUP BY bucket`, cutoff, until, id)
	if e != nil {
		return a, e
	}
	defer rows.Close()
	for rows.Next() {
		var bucket string
		var n, owned, eligible int
		var size int64
		if e = rows.Scan(&bucket, &n, &owned, &eligible, &size); e != nil {
			return a, e
		}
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
	var last string
	e = conn.QueryRowContext(ctx, `SELECT coalesce(max(checked_at),''),coalesce(sum(i.phase='repair_preview'),0),coalesce(sum(i.phase IN ('repair_approved','repair_exchanged')),0),coalesce(sum(i.phase IN ('published_cleanup','repair_cancel_cleanup','repair_abandon_cleanup')),0),coalesce(sum(i.held_reason IS NOT NULL),0)`+integrityFrom, id).Scan(&last, &a.Preview, &a.RepairPending, &a.CleanupPending, &a.IntentHeld)
	if e != nil {
		return a, e
	}
	a.LastVerification, _ = time.Parse(time.RFC3339Nano, last)
	e = conn.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE podcast_id=? AND kind IN ('conflict','unresolved')`, id).Scan(&a.Conflicts)
	if e != nil {
		return a, e
	}
	if version >= 4 {
		var compact int
		if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM identity_overflow WHERE podcast_id=?`, id).Scan(&compact); e != nil {
			return a, e
		}
		a.Conflicts += compact
		if e = conn.QueryRowContext(ctx, `SELECT coalesce(sum(state='retained'),0),coalesce(sum(state!='retained'),0)+(SELECT count(*) FROM companion_limits WHERE podcast_id=?) FROM companion_assets WHERE podcast_id=?`, id, id).Scan(&a.CompanionRetained, &a.CompanionIncomplete); e != nil {
			return a, e
		}
		if version >= 6 {
			var failed int
			if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM companion_declarations d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.podcast_id=? AND d.current_id IS NOT NULL AND d.retry_at>0 AND d.source_generation=p.source_generation AND d.generation=p.generation`, id).Scan(&failed); e != nil {
				return a, e
			}
			a.CompanionIncomplete += failed
		}
		if version >= 7 {
			var omitted int
			if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM companion_overflow WHERE podcast_id=?`, id).Scan(&omitted); e != nil {
				return a, e
			}
			a.CompanionIncomplete += omitted
		}
		if version >= 10 {
			unmatched, e := unmatchedWavPackCorrections(ctx, conn, id)
			if e != nil {
				return a, e
			}
			a.CompanionUnpaired = unmatched
			a.CompanionIncomplete += unmatched
		}
		if version >= 8 {
			var pending int
			if e = conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?1),(SELECT count(*) FROM companion_file_intents WHERE podcast_id=?1)`, id).Scan(&a.CompanionFiles, &pending); e != nil {
				return a, e
			}
			a.CompanionIncomplete += pending
			a.IntentHeld += pending
		}
		if version >= 9 {
			var pending int
			if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM companion_file_repairs WHERE podcast_id=?`, id).Scan(&pending); e != nil {
				return a, e
			}
			a.CompanionIncomplete += pending
			a.IntentHeld += pending
		}
		if version >= 5 {
			if e = conn.QueryRowContext(ctx, `SELECT coalesce(sum(v.status!='verified'),0),coalesce(sum(v.asset_id IS NULL),0),coalesce(sum(v.status='verified' AND (julianday(v.checked_at)<julianday(?) OR julianday(v.checked_at)>julianday(?))),0),coalesce(sum(v.status='verified' AND julianday(v.checked_at)>=julianday(?) AND julianday(v.checked_at)<=julianday(?)),0) FROM companion_assets a LEFT JOIN `+companionVerificationSource(version)+` v ON v.asset_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained'`, cutoff, until, cutoff, until, id).Scan(&a.CompanionDamaged, &a.CompanionUnchecked, &a.CompanionStale, &a.CompanionVerified); e != nil {
				return a, e
			}
			a.CompanionIncomplete += a.CompanionDamaged
		} else {
			a.CompanionUnchecked = a.CompanionRetained
		}

		if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=? AND e.phase='archived'`, id).Scan(&a.Protected); e != nil {
			return a, e
		}
		var pending, restored int
		if e = conn.QueryRowContext(ctx, `SELECT coalesce(sum(pr.restored=0),0),coalesce(sum(pr.restored=1),0) FROM protected_promotions pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?`, id).Scan(&pending, &restored); e != nil {
			return a, e
		}
		a.CleanupPending += pending
		a.IntentHeld += restored
	}
	e = conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM path_claims WHERE podcast_id=? AND reason IN ('unknown','ambiguous'))+(SELECT count(*) FROM path_aliases WHERE podcast_id=? AND reason='nonportable-name')`, id, id).Scan(&a.UnknownPaths)
	if e != nil {
		return a, e
	}
	a.Health = "Unchecked"
	if privacyHeld || a.Held+a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.Conflicts+a.UnknownPaths+a.IntentHeld+a.RepairPending+a.CleanupPending+a.CompanionIncomplete > 0 {
		a.Health = "Degraded"
	} else if a.Owned > 0 && a.Verified == a.Owned && a.Pending == 0 && a.Preview == 0 && a.CompanionUnchecked == 0 && a.CompanionStale == 0 {
		a.Health = "Healthy"
	} else if a.Stale+a.CompanionStale > 0 {
		a.Health = "Stale"
	}
	return a, nil
}
