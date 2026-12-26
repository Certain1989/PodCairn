package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"
)

type artworkIntent struct {
	podcast, folder, name, hash, snapshot, phase string
	dirID, stageID                               intentIdentity
	size, source, generation                     int64
	restored                                     bool
}

func loadArtworkIntent(ctx context.Context, c *catalogue, id string) (artworkIntent, error) {
	v := artworkIntent{podcast: id}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT p.folder_name,a.staged_basename,a.folder_mount,a.folder_device,a.folder_inode,coalesce(a.stage_mount,''),coalesce(a.stage_device,''),coalesce(a.stage_inode,''),a.source_generation,a.generation,a.snapshot_sha256,a.sha256,a.size,a.phase,a.restored FROM artwork_intents a JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.podcast_id=?`, id).Scan(&v.folder, &v.name, &v.dirID.mount, &v.dirID.device, &v.dirID.inode, &v.stageID.mount, &v.stageID.device, &v.stageID.inode, &v.source, &v.generation, &v.snapshot, &v.hash, &v.size, &v.phase, &v.restored)
	})
	return v, e
}

func acquireArtworkV4(ctx context.Context, r *archiveRoots, id, folder string, target *os.File, scope feedControl, data []byte, fault acquisitionFault) (bool, error) {
	name, e := randomName("cover-")
	if e != nil {
		return false, e
	}
	dirID, e := directoryIdentity(target)
	if e != nil {
		return false, e
	}
	// Reserve the exact sidecar claim and durable intent before any scratch
	// creation. A later unknown occupant is never adopted merely by name.
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if !currentArtwork(ctx, tx, id, scope) {
			return errAcquisitionHeld
		}
		var owned, occupied bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM folder_claims WHERE podcast_id=?1 AND exact_name=?2 AND reason='owned' AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=folder_claims.claim_key)),EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=?1 AND (claim_key=?3 OR stem_key=?4)) OR EXISTS(SELECT 1 FROM path_aliases WHERE podcast_id=?1 AND (claim_key=?3 OR stem_key=?4))`, id, folder, foldName(coverFilename), claimStem(coverFilename)).Scan(&owned, &occupied); e != nil {
			return e
		}
		if !owned || occupied {
			return errOccupied
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'sidecar')`, id, coverFilename, foldName(coverFilename), claimStem(coverFilename)); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO artwork_intents(podcast_id,claim_key,staged_basename,folder_mount,folder_device,folder_inode,source_generation,generation,snapshot_sha256,sha256,size,phase) VALUES(?,?,?,?,?,?,?,?,?,?,?,'staging')`, id, foldName(coverFilename), name, dirID.mount, dirID.device, dirID.inode, scope.source, scope.generation, scope.hash, catalogueDigest(data), len(data))
		return e
	})
	if e != nil {
		return false, e
	}
	if e = tripAcquisition(fault, "artwork-intent"); e != nil {
		return false, e
	}
	stage, e := openRegularAt(r.staging, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return false, e
	}
	defer stage.Close()
	if e = tripAcquisition(fault, "artwork-created"); e != nil {
		return false, e
	}
	f, e := inspectIntentFile(r.staging, name)
	if e != nil || f == nil {
		f.close()
		return false, errAcquisitionHeld
	}
	a, ae := stage.Stat()
	b, be := f.file.Stat()
	identity := f.id
	valid := ae == nil && be == nil && os.SameFile(a, b) && f.links == 1 && f.mode == 0600
	f.close()
	if !valid {
		return false, errAcquisitionHeld
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_intents SET stage_mount=?,stage_device=?,stage_inode=? WHERE podcast_id=? AND phase='staging' AND stage_inode IS NULL`, identity.mount, identity.device, identity.inode, id))
	}); e != nil {
		return false, e
	}
	if e = tripAcquisition(fault, "artwork-identified"); e != nil {
		return false, e
	}
	n, we := stage.Write(data)
	pe := stage.Chmod(os.FileMode(r.permissions.fileMode(false)))
	se, ce := stage.Sync(), stage.Close()
	if n != len(data) || we != nil || pe != nil || se != nil || ce != nil || r.staging.Sync() != nil {
		return false, errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "artwork-staged"); e != nil {
		return false, e
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_intents SET phase='prepared' WHERE podcast_id=? AND phase='staging' AND stage_inode=?`, id, identity.inode))
	}); e != nil {
		return false, e
	}
	if e = tripAcquisition(fault, "artwork-prepared"); e != nil {
		return false, e
	}
	e = finishArtwork(ctx, r, id, fault)
	return e == nil, e
}

func artworkMatches(ctx context.Context, f *intentFile, v artworkIntent, links uint64, mode uint32) bool {
	if !f.matches(v.stageID) || f.links != links || f.mode != mode || f.size != v.size || v.size > maxCoverBytes {
		return false
	}
	h, e := digestIntentFileBounded(ctx, f, maxCoverBytes)
	return e == nil && h == v.hash
}

// Only the identified scratch file may be cancelled, or an empty one that was
// not identified yet. A restored file cannot be deleted by inference from its
// reserved name.
func cancelArtwork(ctx context.Context, r *archiveRoots, v artworkIntent, stage *intentFile) error {
	if stage != nil {
		if !stage.scratch(v.stageID) || stage.links != 1 || (stage.mode != 0600 && stage.mode != r.permissions.fileMode(false)) || stage.size > v.size {
			return errAcquisitionHeld
		}
		if e := unix.Unlinkat(int(r.staging.Fd()), v.name, 0); e != nil {
			return e
		}
	}
	if e := r.staging.Sync(); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM artwork_intents WHERE podcast_id=? AND phase!='published_cleanup' AND restored=0`, v.podcast)); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM path_claims WHERE podcast_id=? AND claim_key=? AND reason='sidecar' AND NOT EXISTS(SELECT 1 FROM artwork_evidence a WHERE a.podcast_id=path_claims.podcast_id AND a.claim_key=path_claims.claim_key)`, v.podcast, foldName(coverFilename)))
	})
}

// Reopen the live name before publishing or consuming the last private alias.
func artworkFolderCurrent(ctx context.Context, r *archiveRoots, v artworkIntent) error {
	if e := checkFolderName(ctx, r.media, v.folder); e != nil {
		return e
	}
	d, e := r.openMediaDirectory(v.folder)
	if e != nil {
		return e
	}
	defer d.Close()
	id, e := directoryIdentity(d)
	if e != nil || id != v.dirID {
		return errAcquisitionHeld
	}
	return checkFinalNames(ctx, d, coverFilename, true)
}

// Caller holds the podcast lock (or startup's exclusive writer authority).
// Recovery derives the phase from durable SQL and actual inode topology,
// never repeats a link blindly, and never removes a final archive pathname.
func finishArtwork(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) error {
	v, e := loadArtworkIntent(ctx, r.catalogue, id)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if v.restored {
		return errAcquisitionHeld
	}
	if e = checkFolderName(ctx, r.media, v.folder); e != nil {
		return e
	}
	target, e := r.openMediaDirectory(v.folder)
	if e != nil {
		return e
	}
	defer target.Close()
	dirID, e := directoryIdentity(target)
	if e != nil || dirID != v.dirID {
		return errAcquisitionHeld
	}
	stage, e := inspectIntentFile(r.staging, v.name)
	if e != nil {
		return e
	}
	defer stage.close()
	final, e := inspectIntentFile(target, coverFilename)
	if e != nil {
		return e
	}
	defer final.close()
	if v.phase == "staging" || v.phase == "cancel_cleanup" {
		if final.matches(v.stageID) {
			return errAcquisitionHeld
		}
		if v.phase == "staging" && final == nil && artworkMatches(ctx, stage, v, 1, r.permissions.fileMode(false)) {
			// A complete, independently identified stage can survive a crash
			// before the prepared commit. Re-establish durability before use.
			if e = stage.file.Sync(); e != nil {
				return e
			}
			if e = r.staging.Sync(); e != nil {
				return e
			}
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_intents SET phase='prepared' WHERE podcast_id=? AND phase='staging'`, id))
			}); e != nil {
				return e
			}
			v.phase = "prepared"
		} else {
			return cancelArtwork(ctx, r, v, stage)
		}
	}
	if e = checkFinalNames(ctx, target, coverFilename, true); e != nil {
		return e
	}
	if v.phase == "prepared" {
		if final == nil {
			if !artworkMatches(ctx, stage, v, 1, r.permissions.fileMode(false)) {
				return errAcquisitionHeld
			}
			var current feedControl
			var restricted, limited bool
			e = r.catalogue.read(ctx, func(q *sql.Conn) error {
				var e error
				current, e = loadFeedControl(ctx, q, id)
				if e != nil {
					return e
				}
				restricted, e = contextRestricted(ctx, q, id)
				if e != nil {
					return e
				}
				limited, e = capacityLimited(ctx, q, id)
				return e
			})
			if e != nil {
				return e
			}
			if current.source != v.source || current.generation != v.generation || current.hash != v.snapshot || current.paused || restricted || limited {
				if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_intents SET phase='cancel_cleanup' WHERE podcast_id=? AND phase='prepared'`, id))
				}); e != nil {
					return e
				}
				v.phase = "cancel_cleanup"
				return cancelArtwork(ctx, r, v, stage)
			}
			if !acceptedArtwork(current) {
				return errAcquisitionHeld
			}
			if e = artworkFolderCurrent(ctx, r, v); e != nil {
				return e
			}
			if e = unix.Linkat(int(r.staging.Fd()), v.name, int(target.Fd()), coverFilename, 0); e != nil {
				return e
			}
			if e = tripAcquisition(fault, "artwork-linked"); e != nil {
				return e
			}
			final, e = inspectIntentFile(target, coverFilename)
			if e != nil {
				return e
			}
			defer final.close()
			stage.close()
			stage, e = inspectIntentFile(r.staging, v.name)
			if e != nil {
				return e
			}
			defer stage.close()
		}
		if !artworkMatches(ctx, final, v, 2, r.permissions.fileMode(false)) || !artworkMatches(ctx, stage, v, 2, r.permissions.fileMode(false)) {
			return errAcquisitionHeld
		}
		if e = target.Sync(); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "artwork-final-synced"); e != nil {
			return e
		}
		if e = artworkFolderCurrent(ctx, r, v); e != nil {
			return e
		}
		e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, `INSERT INTO artwork_evidence(podcast_id,claim_key,sha256,size) VALUES(?,?,?,?)`, id, foldName(coverFilename), v.hash, v.size); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `UPDATE podcasts SET cover_failed_at=NULL,cover_failures=0,cover_failure_state='none' WHERE podcast_id=?`, id); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_intents SET phase='published_cleanup' WHERE podcast_id=? AND phase='prepared' AND restored=0`, id))
		})
		if e != nil {
			return e
		}
		if e = tripAcquisition(fault, "artwork-committed"); e != nil {
			return e
		}
		v.phase = "published_cleanup"
	}
	if v.phase != "published_cleanup" {
		return errCatalogue
	}
	var committed bool
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_evidence a JOIN path_claims p ON p.podcast_id=a.podcast_id AND p.claim_key=a.claim_key WHERE a.podcast_id=? AND a.claim_key=? AND a.sha256=? AND a.size=? AND p.reason='sidecar' AND p.exact_name=?)`, id, foldName(coverFilename), v.hash, v.size, coverFilename).Scan(&committed)
	})
	if e != nil {
		return e
	}
	if !committed {
		return errAcquisitionHeld
	}
	links := uint64(1)
	if stage != nil {
		links = 2
		if !artworkMatches(ctx, stage, v, links, r.permissions.fileMode(false)) {
			return errAcquisitionHeld
		}
	}
	if !artworkMatches(ctx, final, v, links, r.permissions.fileMode(false)) {
		return errAcquisitionHeld
	}
	if e = artworkFolderCurrent(ctx, r, v); e != nil {
		return e
	}
	if stage != nil {
		if e = unix.Unlinkat(int(r.staging.Fd()), v.name, 0); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "artwork-unlinked"); e != nil {
			return e
		}
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "artwork-cleanup-synced"); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM artwork_intents WHERE podcast_id=? AND phase='published_cleanup' AND restored=0`, id))
	})
}

func recoverArtworkIntents(ctx context.Context, r *archiveRoots) error {

	cursor := ""
	for {
		var id string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT podcast_id FROM artwork_intents WHERE restored=0 AND podcast_id>? ORDER BY podcast_id LIMIT 1`, cursor).Scan(&id)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		cursor = id
		if e = finishArtwork(ctx, r, id, nil); e != nil {
			if r.catalogue.recoveryRequired() || ctx.Err() != nil {
				return e
			}
			slog.Warn("an interrupted cover download could not be cleaned up yet", "reason", failureReason(e), "podcast", publicID(id))
		}
	}
}

func (s *archiveScheduler) retryArtworkIntent(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.recoveryRequired() {
		return
	}
	var id string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM artwork_intents WHERE restored=0 ORDER BY podcast_id<=?,podcast_id LIMIT 1`, s.artworkRecoveryCursor).Scan(&id)
	})
	if e != nil {
		return
	}
	s.artworkRecoveryCursor = id
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return
	}
	defer unlock()
	if e = finishArtwork(ctx, r, id, nil); e != nil {
		slog.Warn("an interrupted cover download could not be checked again", "reason", failureReason(e), "podcast", publicID(id))
	}
}
