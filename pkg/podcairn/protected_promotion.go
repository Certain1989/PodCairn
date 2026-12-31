package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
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
	q, e := examineProtected(ctx, r, v, f)
	return q.qualified, e
}

type protectedExam struct {
	qualified  bool
	repairable bool // a copy without the damage may pass
	framed     bool
	refused    copyOutcome // the result if it is neither, unless there is none
}

func examineProtected(ctx context.Context, r *archiveRoots, v protectedPromotion, f *intentFile) (protectedExam, error) {
	var out protectedExam
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	scan, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if scan == nil {
		ctx, scan = withAudioScan(ctx, "")
	}
	var meta PodcastMeta
	var ep EpisodeEntry
	var transfer transferProof
	var declared []string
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
		if transfer, declared, e = storedTransfer(ctx, q, v.episode, v.hash); e != nil {
			return e
		}
		return r.catalogue.classify(ctx, q, v.podcast, &meta)
	})
	if e != nil {
		return out, e
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return out, errInspectionUncertain
	}
	j := catalogueJob{reserved: v.name, meta: meta, ep: ep}
	q, e := inspectMediaWithin(ctx, mediaCheckLimit(f.size), func(work context.Context) (qualifiedMedia, error) {
		return inspectCatalogueMedia(work, f.data(), f.size, mediaGeneric, j)
	})
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
		return out, errInspectionUncertain
	}
	noteAssessed(ctx, e)
	out.framed = transfer == transferFramed
	if errors.Is(e, errCheckFault) {
		return out, nil // no result, so it is examined again
	}
	if errors.Is(e, errMediaHeld) {
		out.repairable, out.refused = transfer != transferUnproven && !errors.Is(e, errMediaTime), copyUnrepairable
		if errors.Is(e, errMediaTime) {
			out.refused = copyUndecoded
		}
		return out, nil
	}
	if e != nil {
		return out, e
	}
	out.refused = copyUnrepairable
	if q.format != v.format || q.protected {
		return out, nil
	}
	if !compatibleDeclaration(declaredMediaType(declared), q.family) {
		noteFinding(ctx, findingType)
	}
	// A cut last frame can also be the end of a transfer that broke off. An
	// original without a receipt was stored before schema 37.
	if transfer == transferUnproven || transfer != transferFramed && scan.found(findingCutFrame) {
		return out, nil
	}
	result, e := validateDecoderFile(ctx, f)
	if result != decoderQualified {
		noteUndecided(ctx)
		out.refused = ""
	}
	out.qualified = e == nil && result == decoderQualified
	out.repairable = result == decoderIndeterminate || result == decoderBudget
	return out, e
}

// The caller holds the podcast lock. No intent is created for a persistent
// policy failure, a missing/damaged original, or an occupied destination.
// It returns the open original if a repaired copy may be possible instead.
func beginProtectedPromotion(ctx context.Context, r *archiveRoots, podcast, episode string, fault acquisitionFault) (*copyWork, error) {
	v0, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return nil, e
	}
	if !v0.protected {
		return nil, nil // it has been moved
	}
	if v0.held || v0.size <= 0 || v0.size > maxEpisodeBytes {
		return nil, errAcquisitionHeld // since it was selected
	}
	v := protectedPromotion{episode: episode, podcast: podcast, folder: v0.folder, name: v0.name, format: v0.format, hash: v0.hash, size: v0.size}
	private, public, e := promotionDirs(ctx, r, v)
	if e != nil {
		return nil, e
	}
	defer private.Close()
	defer public.Close()
	if e = checkFinalNames(ctx, private, v.name, true); e != nil {
		return nil, e
	}
	if e = checkFinalNames(ctx, public, v.name, false); e != nil {
		return nil, e
	}
	f, e := inspectIntentFile(private, v.name)
	if e != nil {
		return nil, e
	}
	var work *copyWork
	defer func() {
		if work == nil {
			f.close()
		}
	}()
	if f == nil {
		return nil, errAcquisitionHeld
	}
	v.fileID = f.id
	if e = promotionMatches(ctx, f, v, privateFileMode); e != nil {
		return nil, e
	}
	ctx, _ = withAudioScan(ctx, "")
	ctx = r.withPictureResults(ctx, v.podcast)
	q, e := examineProtected(ctx, r, v, f)
	if e != nil {
		return nil, e
	}
	if !q.qualified {
		e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := recordAssessment(ctx, tx, v.episode); e != nil || q.repairable || q.refused == "" {
				return e
			}
			return recordDeliveryCopy(ctx, tx, v.episode, &deliveryCopy{outcome: q.refused, original: v.hash})
		})
		if e == nil && q.repairable {
			work = &copyWork{target: v, file: f, framed: q.framed}
		}
		return work, e
	}
	v.privateID, e = directoryIdentity(private)
	if e != nil {
		return nil, e
	}
	v.publicID, e = directoryIdentity(public)
	if e != nil {
		return nil, e
	}
	if e = f.file.Sync(); e != nil {
		return nil, e
	}
	if e = private.Sync(); e != nil {
		return nil, e
	}
	if e = public.Sync(); e != nil {
		return nil, e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := recordAssessment(ctx, tx, v.episode); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `INSERT INTO protected_promotions(episode_id,private_mount,private_device,private_inode,public_mount,public_device,public_inode,file_mount,file_device,file_inode,size,sha256) SELECT e.episode_id,?,?,?,?,?,?,?,?,?,?,? FROM episodes e JOIN protected_originals pr ON pr.episode_id=e.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND p.generation=? AND p.held_reason IS NULL AND e.error_code IS NULL AND n.exact_name=? AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)`, v.privateID.mount, v.privateID.device, v.privateID.inode, v.publicID.mount, v.publicID.device, v.publicID.inode, v.fileID.mount, v.fileID.device, v.fileID.inode, v.size, v.hash, v.episode, v.podcast, v.hash, v.size, v0.generation, v.name))
	})
	if e != nil {
		return nil, e
	}
	if e = tripAcquisition(fault, "promotion-prepared"); e != nil {
		return nil, e
	}
	return nil, finishProtectedPromotion(ctx, r, episode, fault)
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
		// The file passed; without a result the next sweep tries again.
		if e := forgetAssessment(ctx, tx, v.episode); e != nil {
			return e
		}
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
			slog.Warn("an episode could not be moved into its podcast folder yet", "reason", failureReason(e), "episode", id)
		}
	}
}

// promotableSQL leaves out originals that may be incomplete, because no
// examination can prove otherwise.
const promotableSQL = `SELECT e.episode_id,e.podcast_id,pp.episode_id IS NOT NULL FROM protected_originals pr CROSS JOIN episodes e ON e.episode_id=pr.episode_id LEFT JOIN protected_promotions pp ON pp.episode_id=e.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.phase='archived' AND (pp.restored=0 OR (pp.episode_id IS NULL AND NOT EXISTS(SELECT 1 FROM media_receipts m WHERE m.episode_id=e.episode_id AND m.sha256=e.final_sha256 AND m.completeness='unproven') AND e.error_code IS NULL AND p.held_reason IS NULL AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id)))`

// receivingSQL selects the originals that only wait for a picture or transcript.
var receivingSQL = strings.Replace(promotableSQL, "p.held_reason IS NULL", "p.held_reason='ancillary-fetch'", 1)

// promotionTarget is a protected original that may be examined again. pending
// marks a promotion that has begun and only needs finishing.
type promotionTarget struct {
	episode, podcast string
	pending          bool
	fresh            bool // from the short list of new originals
}

// promotionOutcome tells the sweep how to go on.
type promotionOutcome string

const (
	promotionBusy     promotionOutcome = "busy"     // the podcast is in use
	promotionExamined promotionOutcome = "examined" // moved, refused or undecided
	promotionFailed   promotionOutcome = "failed"   // something changed meanwhile
)

func tryProtectedPromotion(ctx context.Context, r *archiveRoots, v promotionTarget) promotionOutcome {
	unlock, ok := tryLockPodcast(v.podcast)
	if !ok {
		return promotionBusy
	}
	var work *copyWork
	var e error
	if v.pending {
		e = finishProtectedPromotion(ctx, r, v.episode, nil)
	} else {
		work, e = beginProtectedPromotion(ctx, r, v.podcast, v.episode, nil)
	}
	unlock()
	if work != nil {
		e = makeDeliveryCopy(ctx, r, work)
		work.close()
	}
	if e != nil {
		slog.Warn("an episode could not be moved into its podcast folder yet", "reason", failureReason(e), "podcast", publicID(v.podcast))
		return promotionFailed
	}
	return promotionExamined
}

// examineStoredOriginal looks at the audio of a finished download that was
// kept privately. Most often it only lacks a repaired copy. It reports whether
// the sweep has to do it soon, because the podcast is in use.
func examineStoredOriginal(ctx context.Context, r *archiveRoots, episode string) (later bool) {
	var v promotionTarget
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(`+receivingSQL+` AND pr.episode_id=?)`, episode).Scan(&later); e != nil || later {
			return e
		}
		return q.QueryRowContext(ctx, promotableSQL+` AND pr.episode_id=?`, episode).Scan(&v.episode, &v.podcast, &v.pending)
	})
	if later || errors.Is(e, sql.ErrNoRows) {
		return later
	}
	if e != nil {
		slog.Warn("an episode could not be moved into its podcast folder yet", "reason", failureReason(e), "episode", episode)
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, promotionLimit)
	defer cancel()
	return tryProtectedPromotion(ctx, r, v) != promotionExamined
}

// promotionSweep examines the originals that have no result under the current
// checks, makes repaired copies of those that stay private, and finishes moves
// that were interrupted. An update, or a repaired host, can make a whole
// archive eligible. Results are recorded, so a sweep continues after a restart.
// A new original is examined right after its download; later sweeps take what
// could not be decided then, and come sooner after a failure. The sweep shares
// the media lane and takes turns with the other work there. Coordinator-owned.
type promotionSweep struct {
	cursor    string
	before    int64 // start of the sweep, in milliseconds; later originals are new
	started   int64 // start of the program, in milliseconds
	turn      bool
	failed    bool // in this sweep
	failures  int  // sweeps in a row
	notBefore time.Time
	// New originals that wait while sweeps keep failing. They are examined by
	// themselves, so that they do not repeat all that failed.
	fresh []freshOriginal
}

type freshOriginal struct {
	episode string
	after   time.Time
}

const (
	promotionLimit = 2 * mediaCheckMaximum

	maxFreshOriginals = 64

	promotionSweepRetry    = 5 * time.Second
	promotionSweepInterval = 6 * time.Hour
)

// due reports whether the sweep may take the free media lane. While other work
// is waiting, it goes first and the sweep gets every second turn.
func (p *promotionSweep) due(waiting bool, now time.Time) bool {
	if now.Before(p.notBefore) && p.freshDue(now) < 0 {
		return false
	}
	if waiting && !p.turn {
		p.turn = true
		return false
	}
	p.turn = false
	return true
}

// next selects the following original without using the media lane. After the
// last one it plans the next sweep.
func (p *promotionSweep) next(ctx context.Context, c *catalogue, now time.Time) (promotionTarget, bool) {
	if i := p.freshDue(now); i >= 0 {
		if v, ok := p.nextFresh(ctx, c, i, now); ok || now.Before(p.notBefore) {
			return v, ok
		}
	}
	const rest = ` AND pr.episode_id>? AND coalesce(e.archived_at,0)<? AND (pp.episode_id IS NOT NULL OR NOT EXISTS(SELECT 1 FROM delivery_copies dc WHERE dc.episode_id=e.episode_id AND dc.original=e.final_sha256 AND dc.rules>=? AND (dc.outcome!='undecoded' OR dc.made_at>=?))) ORDER BY pr.episode_id LIMIT 1`
	args := []any{p.cursor, p.before, mediaRules, max(p.started, now.Add(-undecodedRetryInterval).UnixMilli())}
	var v promotionTarget
	passedOver := false
	e := c.read(ctx, func(q *sql.Conn) error {
		// A podcast is passed over while one of its pictures or transcripts is
		// received. That is over soon, so such a sweep must not count as complete.
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE held_reason='ancillary-fetch') AND EXISTS(`+receivingSQL+rest+`)`, args...).Scan(&passedOver); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, promotableSQL+rest, args...).Scan(&v.episode, &v.podcast, &v.pending)
	})
	p.failed = p.failed || passedOver
	switch {
	case errors.Is(e, sql.ErrNoRows):
		wait, failures := promotionSweepInterval, 0
		if p.failed {
			failures = p.failures + 1
			wait = min(wait, promotionSweepRetry<<min(p.failures, 16))
		}
		at := now.Add(wait)
		*p = promotionSweep{started: p.started, before: at.UnixMilli(), notBefore: at, failures: failures, fresh: p.fresh}
	case e != nil:
		p.notBefore = now.Add(promotionSweepRetry)
	}
	return v, e == nil
}

func (p *promotionSweep) wakeAt() time.Time {
	at := p.notBefore
	for _, v := range p.fresh {
		at = minTime(at, v.after)
	}
	return at
}

// freshDue returns the new original that has waited longest, or -1.
func (p *promotionSweep) freshDue(now time.Time) int {
	due := -1
	for i, v := range p.fresh {
		if !now.Before(v.after) && (due < 0 || v.after.Before(p.fresh[due].after)) {
			due = i
		}
	}
	return due
}

func (p *promotionSweep) nextFresh(ctx context.Context, c *catalogue, i int, now time.Time) (promotionTarget, bool) {
	v, episode := promotionTarget{fresh: true}, p.fresh[i].episode
	var receiving bool
	e := c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(`+receivingSQL+` AND pr.episode_id=?)`, episode).Scan(&receiving); e != nil || receiving {
			return e
		}
		return q.QueryRowContext(ctx, promotableSQL+` AND pr.episode_id=?`, episode).Scan(&v.episode, &v.podcast, &v.pending)
	})
	switch {
	case errors.Is(e, sql.ErrNoRows):
		p.fresh = slices.Delete(p.fresh, i, i+1)
	case e != nil || receiving:
		p.fresh[i].after = now.Add(promotionSweepRetry)
	default:
		return v, true
	}
	return v, false
}

// soon plans a sweep for an original that could not be examined right after its
// download. One that is under way does not include it, but is followed soon.
func (p *promotionSweep) soon(episode string, now time.Time) {
	if p.failures > 0 {
		// With more than these, the rest waits for the next sweep, which keeps its
		// pause. It takes everything that is stored before it begins.
		if len(p.fresh) < maxFreshOriginals {
			p.fresh = append(p.fresh, freshOriginal{episode, now.Add(promotionSweepRetry)})
		} else if now.UnixMilli() >= p.before {
			p.failed = true
		}
		return
	}
	if now.UnixMilli() >= p.before { // it has begun, or will without this one
		p.failed = true
		return
	}
	if at := now.Add(promotionSweepRetry); at.Before(p.notBefore) {
		p.notBefore, p.before = at, at.UnixMilli()
	}
}

func (p *promotionSweep) apply(v promotionTarget, outcome promotionOutcome, now time.Time) {
	if v.fresh {
		i := slices.IndexFunc(p.fresh, func(f freshOriginal) bool { return f.episode == v.episode })
		if i >= 0 && outcome == promotionBusy {
			p.fresh[i].after = now.Add(promotionSweepRetry)
			return
		}
		if i >= 0 {
			p.fresh = slices.Delete(p.fresh, i, i+1)
		}
		p.failed = p.failed || outcome == promotionFailed
		return
	}
	if outcome == promotionBusy {
		p.notBefore = now.Add(promotionSweepRetry)
		return
	}
	p.cursor = v.episode
	p.failed = p.failed || outcome == promotionFailed
}
