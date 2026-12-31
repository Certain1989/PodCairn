package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

var errRecordingNotRemovable = errors.New("only an additional version can be removed")

// The feed would bring an "other version" back while the podcast archives
// them, so those can only be removed once that choice is off.
const removableRecordingSQL = `(NOT EXISTS(SELECT 1 FROM supplement_roles r WHERE r.podcast_id=d.podcast_id AND r.declaration_id=d.declaration_id AND r.role NOT IN ('replacement','alternate')) AND (p.extra_audio=0 OR NOT EXISTS(SELECT 1 FROM supplement_roles r WHERE r.podcast_id=d.podcast_id AND r.declaration_id=d.declaration_id AND r.role='alternate')))`

// removeRecording deletes one additional recording of an episode on the
// operator's request. The episode's own recording is not a companion and can
// never be named here. The caller holds the podcast lock.
func removeRecording(ctx context.Context, r *archiveRoots, podcast, episode, declaration string, fault acquisitionFault) error {
	if !validCompanionID(declaration) || !validRootBinding(episode) {
		return errSettings
	}
	var asset string
	var removable, busy, shared bool
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(d.current_id,''),`+removableRecordingSQL+`,p.held_reason IS NOT NULL OR EXISTS(SELECT 1 FROM companion_file_intents i WHERE i.podcast_id=d.podcast_id) OR EXISTS(SELECT 1 FROM companion_file_repairs f WHERE f.podcast_id=d.podcast_id) OR EXISTS(SELECT 1 FROM deletion_intents x WHERE x.podcast_id=d.podcast_id),EXISTS(SELECT 1 FROM companion_versions v WHERE v.asset_id=d.current_id AND v.declaration_id!=d.declaration_id) FROM companion_declarations d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.declaration_id=? AND d.podcast_id=? AND d.episode_id=? AND d.kind='audio'`, declaration, podcast, episode).Scan(&asset, &removable, &busy, &shared)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return errStaleSettings
	}
	if e != nil {
		return e
	}
	if !removable {
		return errRecordingNotRemovable
	}
	if busy {
		return errWriterBusy
	}
	release := func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE audio_changes SET state='dismissed' WHERE episode_id=? AND state='kept' AND locator IN (SELECT locator FROM supplement_roles WHERE podcast_id=? AND declaration_id=? AND role='replacement')`, episode, podcast, declaration); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `DELETE FROM supplement_roles WHERE podcast_id=? AND declaration_id=? AND role='replacement'`, podcast, declaration); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `UPDATE supplement_roles SET declaration_id=NULL WHERE podcast_id=? AND declaration_id=?`, podcast, declaration)
		return e
	}
	if asset == "" || shared {
		// Nothing was downloaded yet, or another place still uses the file.
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := release(tx); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=? AND state='pending'`, declaration); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_declarations WHERE declaration_id=? AND podcast_id=?`, declaration, podcast))
		})
	}
	// Refuse unexpected bytes before anything is promised.
	f, dir, e := openRemovableRecording(ctx, r, podcast, asset)
	if e != nil {
		return e
	}
	f.close()
	dir.Close()
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := release(tx); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_removals(asset_id,podcast_id,phase,requested_at) VALUES(?,?,'unlinking',?)`, asset, podcast, time.Now().UnixMilli()))
	}); e != nil {
		return e
	}
	return finishRecordingRemoval(ctx, r, podcast, asset, fault)
}

// openRemovableRecording proves the exact recorded bytes. A missing file is
// reported as nil; there is nothing left to delete then.
func openRemovableRecording(ctx context.Context, r *archiveRoots, podcast, asset string) (*intentFile, *os.File, error) {
	claim, e := companionClaim(ctx, r.catalogue, podcast, asset)
	if e != nil {
		return nil, nil, e
	}
	dir, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return nil, nil, e
	}
	f, e := inspectIntentFile(dir, companionFilename(asset))
	if e == nil && f != nil && !exactCompanionFile(ctx, f, claim.size, claim.hash) {
		e = errors.Join(otherFile(f), ctx.Err())
	}
	if e != nil {
		f.close()
		dir.Close()
		return nil, nil, e
	}
	return f, dir, nil
}

// finishRecordingRemoval carries out a journaled removal. It can be repeated
// after any interruption: the journal names the only file it may delete.
func finishRecordingRemoval(ctx context.Context, r *archiveRoots, podcast, asset string, fault acquisitionFault) error {
	if e := tripAcquisition(fault, "recording-journaled"); e != nil {
		return e
	}
	f, dir, e := openRemovableRecording(ctx, r, podcast, asset)
	if e != nil {
		return e
	}
	defer dir.Close()
	defer f.close()
	if f != nil {
		name := companionFilename(asset)
		current, e := inspectIntentFile(dir, name)
		if e != nil {
			return e
		}
		same := current.matches(f.id) && current.links == 1 && current.size == f.size
		current.close()
		if !same {
			return errAcquisitionHeld
		}
		if e = unix.Unlinkat(int(dir.Fd()), name, 0); e != nil {
			return e
		}
	}
	if e = tripAcquisition(fault, "recording-unlinked"); e != nil {
		return e
	}
	if e = dir.Sync(); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE companion_removals SET phase='removed' WHERE asset_id=? AND podcast_id=? AND phase='unlinking'`, asset, podcast)); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `DELETE FROM companion_declarations WHERE podcast_id=? AND current_id=?`, podcast, asset); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_files WHERE asset_id=?`, asset)); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=? AND podcast_id=?`, asset, podcast))
	})
}

// recoverRecordingRemovals continues journaled removals after an interruption,
// those of additional recordings and those of surplus versions of extras.
func recoverRecordingRemovals(ctx context.Context, r *archiveRoots) (result error) {
	// The pictures of a chapter file go before the chapter file itself.
	order, cursor := -1, ""
	for {
		var podcast, asset string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT v.podcast_id,v.asset_id,a.parent_id IS NULL FROM companion_removals v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE (a.parent_id IS NULL,v.asset_id)>(?,?) ORDER BY 3,2 LIMIT 1`, order, cursor).Scan(&podcast, &asset, &order)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return result
		}
		if e != nil {
			return e
		}
		cursor = asset
		unlock, ok := tryLockPodcast(podcast)
		if !ok {
			continue
		}
		e = finishRecordingRemoval(ctx, r, podcast, asset, nil)
		unlock()
		if e != nil {
			if ctx.Err() != nil || r.catalogue.recoveryRequired() {
				return e
			}
			slog.Warn("an old version could not be removed yet", "reason", failureReason(e), "podcast", publicID(podcast))
			result = errors.Join(result, e)
		}
	}
}
