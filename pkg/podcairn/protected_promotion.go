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

// Promotion is an ownership-preserving move, not a repair or new acquisition.
// A previously protected file becomes eligible only after fresh qualification
// of its exact original bytes against the current disclosure context.
type protectedPromotion struct {
	episode, podcast, folder, name, format, hash string
	privateID, publicID, fileID                  intentIdentity
	size                                         int64
	restored                                     bool
}

func loadProtectedPromotion(ctx context.Context, c *catalogue, episode string) (protectedPromotion, error) {
	v := protectedPromotion{episode: episode}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.podcast_id,p.folder_name,n.exact_name,e.format,i.sha256,i.size,i.private_mount,i.private_device,i.private_inode,i.public_mount,i.public_device,i.public_inode,i.file_mount,i.file_device,i.file_inode,i.restored FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE i.episode_id=? AND e.phase='archived' AND e.final_sha256=i.sha256 AND e.final_size=i.size`, episode).Scan(&v.podcast, &v.folder, &v.name, &v.format, &v.hash, &v.size, &v.privateID.mount, &v.privateID.device, &v.privateID.inode, &v.publicID.mount, &v.publicID.device, &v.publicID.inode, &v.fileID.mount, &v.fileID.device, &v.fileID.inode, &v.restored)
	})
	return v, e
}

func promotionDirs(ctx context.Context, r *archiveRoots, v protectedPromotion) (private, public *os.File, result error) {
	if e := checkFolderName(ctx, r.media, v.folder); e != nil {
		return nil, nil, e
	}
	private, e := protectedDirectory(ctx, r, v.podcast, false)
	if e != nil {
		return nil, nil, e
	}
	public, e = r.openMediaDirectory(v.folder)
	if e != nil {
		private.Close()
		return nil, nil, e
	}
	defer func() {
		if result != nil {
			private.Close()
			public.Close()
		}
	}()
	a, e := directoryIdentity(private)
	if e != nil {
		return private, public, e
	}
	b, e := directoryIdentity(public)
	if e != nil {
		return private, public, e
	}
	if v.privateID.inode != "" && a != v.privateID || v.publicID.inode != "" && b != v.publicID || a.mount != b.mount || a.device != b.device {
		return private, public, errAcquisitionHeld
	}
	return private, public, nil
}

func promotionMatches(ctx context.Context, f *intentFile, v protectedPromotion, mode uint32) error {
	if !f.matches(v.fileID) || f.links != 1 || f.mode != mode || f.size != v.size {
		return errAcquisitionHeld
	}
	h, e := digestIntentFile(ctx, f)
	if e != nil {
		return e
	}
	if h != v.hash {
		return errAcquisitionHeld
	}
	return nil
}

func promotionQualified(ctx context.Context, r *archiveRoots, v protectedPromotion, f *intentFile) (bool, error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	var meta PodcastMeta
	var ep EpisodeEntry
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		meta, e = catalogueMeta(ctx, q, v.podcast)
		if e != nil {
			return e
		}
		var eligible bool
		if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN protected_originals a ON a.episode_id=e.episode_id WHERE e.episode_id=? AND e.podcast_id=? AND e.error_code IS NULL AND p.held_reason IS NULL AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id))`, v.episode, v.podcast).Scan(&eligible); e != nil {
			return e
		}
		if meta.Invalid || !eligible {
			return errAcquisitionHeld
		}
		if e = q.QueryRowContext(ctx, `SELECT identity_kind,coalesce(guid,'') FROM episodes WHERE episode_id=?`, v.episode).Scan(&ep.IdentityKind, &ep.GUID); e != nil {
			return e
		}
		return classifyCatalogue(ctx, q, v.podcast, &meta)
	})
	if e != nil {
		return false, e
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return false, errInspectionUncertain
	}
	j := catalogueJob{reserved: v.name, meta: meta, ep: ep}
	q, e := inspectMediaWithin(ctx, mediaCheckLimit(f.size), func(work context.Context) (qualifiedMedia, error) {
		return inspectCatalogueMedia(work, f.file, f.size, mediaGeneric, j)
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
		return false, errInspectionUncertain
	}
	noteAssessed(ctx, e)
	if errors.Is(e, errMediaHeld) || errors.Is(e, errMediaType) {
		return false, nil
	}
	if e != nil || q.format != v.format || q.protected {
		return false, e
	}
	result, e := validateDecoderFile(ctx, f)
	if result != decoderQualified {
		noteUndecided(ctx)
	}
	return e == nil && result == decoderQualified, e
}

// The caller holds the podcast lock. No intent is created for a persistent
// policy failure, a missing/damaged original, or an occupied destination.
func beginProtectedPromotion(ctx context.Context, r *archiveRoots, podcast, episode string, fault acquisitionFault) error {

	v0, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return e
	}
	if !v0.protected || v0.held || v0.size <= 0 || v0.size > maxEpisodeBytes {
		return nil
	}
	v := protectedPromotion{episode: episode, podcast: podcast, folder: v0.folder, name: v0.name, format: v0.format, hash: v0.hash, size: v0.size}
	private, public, e := promotionDirs(ctx, r, v)
	if e != nil {
		return e
	}
	defer private.Close()
	defer public.Close()
	if e = checkFinalNames(ctx, private, v.name, true); e != nil {
		return e
	}
	if e = checkFinalNames(ctx, public, v.name, false); e != nil {
		return e
	}
	f, e := inspectIntentFile(private, v.name)
	if e != nil {
		return e
	}
	defer f.close()
	if f == nil {
		return errAcquisitionHeld
	}
	v.fileID = f.id
	if e = promotionMatches(ctx, f, v, privateFileMode); e != nil {
		return e
	}
	ctx, _ = withAudioScan(ctx, "")
	ok, e := promotionQualified(ctx, r, v, f)
	if e != nil {
		return e
	}
	if !ok {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error { return recordAssessment(ctx, tx, v.episode) })
	}
	v.privateID, e = directoryIdentity(private)
	if e != nil {
		return e
	}
	v.publicID, e = directoryIdentity(public)
	if e != nil {
		return e
	}
	if e = f.file.Sync(); e != nil {
		return e
	}
	if e = private.Sync(); e != nil {
		return e
	}
	if e = public.Sync(); e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := recordAssessment(ctx, tx, v.episode); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `INSERT INTO protected_promotions(episode_id,private_mount,private_device,private_inode,public_mount,public_device,public_inode,file_mount,file_device,file_inode,size,sha256) SELECT e.episode_id,?,?,?,?,?,?,?,?,?,?,? FROM episodes e JOIN protected_originals pr ON pr.episode_id=e.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND p.generation=? AND p.held_reason IS NULL AND e.error_code IS NULL AND n.exact_name=? AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)`, v.privateID.mount, v.privateID.device, v.privateID.inode, v.publicID.mount, v.publicID.device, v.publicID.inode, v.fileID.mount, v.fileID.device, v.fileID.inode, v.size, v.hash, v.episode, v.podcast, v.hash, v.size, v0.generation, v.name))
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "promotion-prepared"); e != nil {
		return e
	}
	return finishProtectedPromotion(ctx, r, episode, fault)
}

// Recover either side of the atomic move. Never adopt a destination by digest
// alone, never overwrite, and never unlink an unrelated entry. A pre-move
// journal can be cancelled if the disclosure policy is no longer satisfied.
func finishProtectedPromotion(ctx context.Context, r *archiveRoots, episode string, fault acquisitionFault) error {
	v, e := loadProtectedPromotion(ctx, r.catalogue, episode)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if v.restored {
		return errAcquisitionHeld
	}
	private, public, e := promotionDirs(ctx, r, v)
	if e != nil {
		return e
	}
	defer private.Close()
	defer public.Close()
	a, e := inspectIntentFile(private, v.name)
	if e != nil {
		return e
	}
	defer a.close()
	b, e := inspectIntentFile(public, v.name)
	if e != nil {
		return e
	}
	defer b.close()
	if a != nil {
		if e = promotionMatches(ctx, a, v, privateFileMode); e != nil {
			return e
		}
		if e = checkFinalNames(ctx, private, v.name, true); e != nil {
			return e
		}
		// An unrelated public occupant is never removed or adopted. As the
		// owned original has not moved, it is safe to cancel this intent.
		e = checkFinalNames(ctx, public, v.name, false)
		if b != nil || errors.Is(e, errOccupied) {
			return cancelProtectedPromotion(ctx, r, v)
		}
		if e != nil {
			return e
		}
		ok, e := promotionQualified(ctx, r, v, a)
		if e != nil {
			return e
		}
		if !ok {
			return cancelProtectedPromotion(ctx, r, v)
		}
		// Reopen both live directory names before using the recorded handles.
		ap, bp, e := promotionDirs(ctx, r, v)
		if e != nil {
			return e
		}
		ap.Close()
		bp.Close()
		if e = tripAcquisition(fault, "promotion-before-rename"); e != nil {
			return e
		}
		if e = unix.Renameat2(int(private.Fd()), v.name, int(public.Fd()), v.name, unix.RENAME_NOREPLACE); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "promotion-renamed"); e != nil {
			return e
		}
		b, e = inspectIntentFile(public, v.name)
		if e != nil {
			return e
		}
		defer b.close()
	} else if b == nil {
		return errAcquisitionHeld
	}
	// The durable intent binds the inode and both namespaces. Before the
	// move only 0600 is admissible; after the move recovery may observe
	// either the private mode or the completed reader-mode transition.
	if b == nil || (b.mode != privateFileMode && b.mode != r.permissions.fileMode(false)) {
		return errAcquisitionHeld
	}
	if e = promotionMatches(ctx, b, v, b.mode); e != nil {
		return e
	}
	if e = checkFinalNames(ctx, private, v.name, false); e != nil {
		return e
	}
	if e = checkFinalNames(ctx, public, v.name, true); e != nil {
		return e
	}
	ap, bp, e := promotionDirs(ctx, r, v)
	if e != nil {
		return e
	}
	ap.Close()
	bp.Close()
	if b.mode != r.permissions.fileMode(false) {
		ok, e := promotionQualified(ctx, r, v, b)
		if e != nil {
			return e
		}
		if !ok {
			return errAcquisitionHeld
		}
		if e = tripAcquisition(fault, "promotion-before-chmod"); e != nil {
			return e
		}
		if b.file.Chmod(os.FileMode(r.permissions.fileMode(false))) != nil {
			return errAcquisitionHeld
		}
		if e = tripAcquisition(fault, "promotion-chmod"); e != nil {
			return e
		}
	}
	if e = b.file.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "promotion-file-synced"); e != nil {
		return e
	}
	current, e := inspectIntentFile(public, v.name)
	if e != nil || promotionMatches(ctx, current, v, r.permissions.fileMode(false)) != nil {
		current.close()
		return errAcquisitionHeld
	}
	current.close()
	if e = public.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "promotion-public-synced"); e != nil {
		return e
	}
	if e = private.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "promotion-private-synced"); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM protected_promotions WHERE episode_id=? AND restored=0`, episode)); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM protected_originals WHERE episode_id=?`, episode)); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status='verified',checked_at=? WHERE episode_id=? AND phase='archived' AND final_sha256=? AND final_size=?`, time.Now().UnixMilli(), episode, v.hash, v.size)); e != nil {
			return e
		}
		return tripAcquisition(fault, "promotion-before-commit")
	})
}
func cancelProtectedPromotion(ctx context.Context, r *archiveRoots, v protectedPromotion) error {
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM protected_promotions WHERE episode_id=? AND restored=0`, v.episode))
	})
}

func recoverProtectedPromotions(ctx context.Context, r *archiveRoots) error {

	cursor := ""
	for {
		var id string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT episode_id FROM protected_promotions WHERE restored=0 AND episode_id>? ORDER BY episode_id LIMIT 1`, cursor).Scan(&id)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		cursor = id
		if e = finishProtectedPromotion(ctx, r, id, nil); e != nil {
			if ctx.Err() != nil || r.catalogue.recoveryRequired() {
				return e
			}
			slog.Warn("protected promotion incomplete", "reason", failureReason(e))
		}
	}
}

// promotableSQL leaves out originals whose declared type contradicted their
// content: that is not visible in the stored file.
const promotableSQL = `SELECT e.episode_id,e.podcast_id,pp.episode_id IS NOT NULL FROM protected_originals pr CROSS JOIN episodes e ON e.episode_id=pr.episode_id LEFT JOIN protected_promotions pp ON pp.episode_id=e.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.phase='archived' AND (pp.restored=0 OR (pp.episode_id IS NULL AND pr.reason<>'unsupported-content-type' AND e.error_code IS NULL AND p.held_reason IS NULL AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id)))`

// promotionTarget is a protected original that may be examined again. pending
// marks a promotion that has begun and only needs finishing.
type promotionTarget struct {
	episode, podcast string
	pending          bool
}

func selectPromotion(ctx context.Context, c *catalogue, query string, args ...any) (v promotionTarget, e error) {
	e = c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, query, args...).Scan(&v.episode, &v.podcast, &v.pending)
	})
	return v, e
}

// tryProtectedPromotion reports false when the podcast is in use.
func tryProtectedPromotion(ctx context.Context, r *archiveRoots, v promotionTarget) bool {
	unlock, ok := tryLockPodcast(v.podcast)
	if !ok {
		return false
	}
	defer unlock()
	var e error
	if v.pending {
		e = finishProtectedPromotion(ctx, r, v.episode, nil)
	} else {
		e = beginProtectedPromotion(ctx, r, v.podcast, v.episode, nil)
	}
	if e != nil {
		slog.Warn("protected promotion incomplete", "reason", failureReason(e), "podcast", publicID(v.podcast))
	}
	return true
}

func (s *archiveScheduler) retryProtectedPromotion(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.recoveryRequired() {
		return
	}
	v, e := selectPromotion(ctx, r.catalogue, promotableSQL+` ORDER BY e.episode_id<=?,e.episode_id LIMIT 1`, s.promotionCursor)
	if e != nil {
		return
	}
	s.promotionCursor = v.episode
	tryProtectedPromotion(ctx, r, v)
}

// promotionSweep examines every original that was protected before the start
// and has no result under the current checks. An update, or a repaired host,
// can make a whole archive eligible, which the single attempt per poll pass
// would take weeks to work through. Results are recorded, so an interrupted
// sweep continues after a restart. It shares the media lane and takes turns
// with downloads.
// Coordinator-owned.
type promotionSweep struct {
	cursor         string
	before         int64 // start, in milliseconds; later originals are new
	finished, turn bool
	notBefore      time.Time
}

const promotionSweepRetry = 5 * time.Second

// due reports whether the sweep may take the free media lane. While downloads
// are active they go first and the sweep gets every second turn.
func (p *promotionSweep) due(downloads bool, now time.Time) bool {
	if p.finished || now.Before(p.notBefore) {
		return false
	}
	if downloads && !p.turn {
		p.turn = true
		return false
	}
	p.turn = false
	return true
}

// next selects the following original without using the media lane.
func (p *promotionSweep) next(ctx context.Context, c *catalogue, now time.Time) (promotionTarget, bool) {
	v, e := selectPromotion(ctx, c, promotableSQL+` AND pr.episode_id>? AND coalesce(e.archived_at,0)<? AND (pp.episode_id IS NOT NULL OR NOT EXISTS(SELECT 1 FROM media_assessments a WHERE a.episode_id=e.episode_id AND a.rules>=?)) ORDER BY pr.episode_id LIMIT 1`, p.cursor, p.before, mediaRules)
	p.finished = errors.Is(e, sql.ErrNoRows)
	if e != nil {
		p.notBefore = now.Add(promotionSweepRetry)
	}
	return v, e == nil
}

func (p *promotionSweep) apply(v promotionTarget, examined bool, now time.Time) {
	if examined {
		p.cursor = v.episode
	} else {
		p.notBefore = now.Add(promotionSweepRetry)
	}
}
