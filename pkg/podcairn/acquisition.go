package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// This layer is used only under the dual-root writer locks. The caller must
// serialize source edits and publication; recovery runs before scheduling.
// An interrupted operation retains its intent, never deletes a final name.
var errAcquisitionHeld = errors.New("acquisition requires reconciliation")

// An operational inspection failure is not proof that the path is ineligible.
var errInspectionUncertain = errors.Join(errUnsafePath, errors.New("file inspection incomplete"))

type intentIdentity struct{ mount, device, inode string }
type intentFile struct {
	file   *os.File
	id     intentIdentity
	size   int64
	links  uint64
	mode   uint32
	change *rssChangeToken // set only on RSS opens
	recipe *deliveryRecipe // of the repaired copy to deliver instead of the file
	failed *atomic.Bool    // see watchedReads
	opened unix.Stat_t     // its state then

	podcast, object string // whose file it is, on RSS opens
}

// data reads the file for a check, see watchedReads.
func (f *intentFile) data() io.ReaderAt {
	if f.failed == nil {
		return f.file
	}
	return watchedReads{f.file, f.size, f.failed}
}

// verdict is the result e of a check that read the file through data.
func (f *intentFile) verdict(e error) error {
	return watchedReads{f.file, f.size, f.failed}.verdict(e)
}

// watchedReads remembers whether a read failed, or the file ended before its
// size when it was opened. A check of audio, pictures or texts has three
// results: the content is good, it is refused, or nobody could look at it (see
// unseen). The code that reads a format reports a failed read as if the content
// were wrong, or overlooks it. So every check reads through this and passes its
// result through verdict.
type watchedReads struct {
	src    io.ReaderAt
	size   int64
	failed *atomic.Bool
}

func watchReads(src io.ReaderAt, size int64) watchedReads {
	return watchedReads{src, size, new(atomic.Bool)}
}

func (r watchedReads) ReadAt(b []byte, at int64) (int, error) {
	n, e := r.src.ReadAt(b, at)
	if e != nil && at >= 0 && (e != io.EOF || at+int64(n) < r.size && n < len(b)) {
		r.failed.Store(true)
	}
	return n, e
}

// verdict is e, unless a read failed. Then nothing is known about the content,
// whatever e says. This does not depend on the time that is left, because a
// check can go on after the request that began it.
func (r watchedReads) verdict(e error) error {
	if r.failed == nil || !r.failed.Load() || errors.Is(e, errCheckFault) {
		return e
	}
	return errInspectionUncertain
}

// unlessBusy is the refusal for a read that failed or found an unusable state.
// After a read that the catalogue had no time for, nothing is known, so it is
// only busy.
func unlessBusy(e, refusal error) error {
	if errors.Is(e, errWriterBusy) {
		return errWriterBusy
	}
	return refusal
}

// unseen reports whether a check ended without a result about the content: the
// file could not be read, or the program has a fault. Whatever was checked is
// left out this time, and nothing is given up or remembered.
func unseen(e error) bool {
	return errors.Is(e, errInspectionUncertain) || errors.Is(e, errCheckFault)
}

// refused reports whether a check found the content or its file unfit, or gone.
// Only then may a result be given up or a refusal be remembered. After any other
// error nothing is known about it.
func refused(e error) bool {
	return !unseen(e) && !errors.Is(e, context.Canceled) && !errors.Is(e, context.DeadlineExceeded) && (errors.Is(e, errMediaHeld) || errors.Is(e, errAcquisitionHeld) || errors.Is(e, errRSSDigestMismatch) || errors.Is(e, errCover) || errors.Is(e, sql.ErrNoRows))
}

// content is what an app gets, which is the file itself or a repaired copy.
func (f *intentFile) content() io.ReaderAt {
	if f.recipe != nil {
		return assembledMedia{f.data(), f.recipe}
	}
	return f.data()
}

func (f *intentFile) contentSize() int64 {
	if f.recipe != nil {
		return f.recipe.size
	}
	return f.size
}

func inspectIntentFile(dir *os.File, name string) (*intentFile, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	fd, err := unix.Openat2(int(dir.Fd()), name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) {
			return nil, errUnsafePath
		}
		return nil, errInspectionUncertain
	}
	f := os.NewFile(uintptr(fd), name)
	var s unix.Stat_t
	m, e := mountIdentity(f)
	if e != nil || unix.Fstat(fd, &s) != nil {
		_ = f.Close()
		return nil, errInspectionUncertain
	}
	if s.Mode&unix.S_IFMT != unix.S_IFREG || s.Nlink < 1 || s.Nlink > 2 || !serviceOwned(s) {
		_ = f.Close()
		return nil, errUnsafePath
	}
	if e = checkNoACL(fd, false); e != nil {
		_ = f.Close()
		return nil, e
	}
	return &intentFile{file: f, id: intentIdentity{strconv.FormatUint(m, 10), strconv.FormatUint(uint64(s.Dev), 10), strconv.FormatUint(s.Ino, 10)}, size: s.Size, links: uint64(s.Nlink), mode: s.Mode & 07777, failed: new(atomic.Bool), opened: s}, nil
}
func (f *intentFile) close() {
	if f != nil {
		_ = f.file.Close()
	}
}
func (f *intentFile) matches(id intentIdentity) bool { return f != nil && id.inode != "" && f.id == id }

// scratch reports a file in staging that its unfinished intent may remove. A
// crash directly after the creation leaves no recorded identity. The intent
// already named the file by then, with a random name, and nothing is written
// before the identity is recorded. So an empty one is that file, and holds
// nothing to preserve; one with any content stays an unknown file.
func (f *intentFile) scratch(id intentIdentity) bool {
	return f.matches(id) || f != nil && id == (intentIdentity{}) && f.size == 0 && f.links == 1 && f.mode == 0600 && privateRegular(f.file)
}

// Bounded streaming digest, with before/after identity and metadata checks.
// No ownership decision is based on digest alone.
func digestIntentFile(ctx context.Context, f *intentFile) (string, error) {
	return digestIntentFileBounded(ctx, f, maxEpisodeBytes)
}

func digestIntentFileBounded(ctx context.Context, f *intentFile, limit int64) (string, error) {
	if f == nil || f.size < 0 || f.size > limit {
		return "", errMediaHeld
	}
	var a, b unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &a) != nil || !serviceOwned(a) || a.Size != f.size || uint64(a.Nlink) != f.links || a.Mode&07777 != f.mode || !noExtendedACL(int(f.file.Fd()), false) {
		return "", errAcquisitionHeld
	}
	h := sha256.New()
	r := io.NewSectionReader(f.data(), 0, f.size)
	buf := make([]byte, 64<<10)
	var read int64
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, e := r.Read(buf)
		if n > 0 {
			read += int64(n)
			_, _ = h.Write(buf[:n])
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", errAcquisitionHeld
		}
	}
	if read != f.size || unix.Fstat(int(f.file.Fd()), &b) != nil || !statStable(a, b) || !noExtendedACL(int(f.file.Fd()), false) {
		return "", errAcquisitionHeld
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

type acquisitionIntent struct {
	id, episode, podcast, folder, kind, phase, stage, final, hash, format, hold, episodePhase string
	stageID, rawID                                                                            intentIdentity
	size, source, generation                                                                  int64
	currentSource, currentGeneration                                                          int64
	protected                                                                                 bool
	podcastHold                                                                               string
}

func loadAcquisitionIntent(ctx context.Context, c *catalogue, id string) (acquisitionIntent, error) {
	var v acquisitionIntent
	err := c.read(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `SELECT i.txn_id,i.episode_id,e.podcast_id,p.folder_name,i.kind,i.phase,i.staged_basename,coalesce(i.final_name,''),coalesce(i.prepared_sha256,''),coalesce(i.prepared_format,''),coalesce(i.held_reason,''),e.phase,coalesce(i.stage_mount,''),coalesce(i.stage_device,''),coalesce(i.stage_inode,''),coalesce(i.raw_mount,''),coalesce(i.raw_device,''),coalesce(i.raw_inode,''),coalesce(i.prepared_size,0),i.source_generation,i.generation,p.source_generation,p.generation,coalesce(p.held_reason,'') FROM intents i JOIN episodes e ON e.episode_id=i.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE i.txn_id=?`, id).Scan(&v.id, &v.episode, &v.podcast, &v.folder, &v.kind, &v.phase, &v.stage, &v.final, &v.hash, &v.format, &v.hold, &v.episodePhase, &v.stageID.mount, &v.stageID.device, &v.stageID.inode, &v.rawID.mount, &v.rawID.device, &v.rawID.inode, &v.size, &v.source, &v.generation, &v.currentSource, &v.currentGeneration, &v.podcastHold)
		if e != nil {
			return e
		}

		return conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=?)`, v.episode).Scan(&v.protected)
	})
	return v, err
}
func exactlyOne(r sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil || n != 1 {
		return errCatalogue
	}
	return nil
}

// Begin before any file creation. Retain a previous reservation on retry.
func beginAcquisition(ctx context.Context, c *catalogue, episode string, source, generation int64) (string, error) {
	return beginAcquisitionWithFault(ctx, c, episode, source, generation, nil)
}
func beginAcquisitionWithFault(ctx context.Context, c *catalogue, episode string, source, generation int64, fault acquisitionFault) (string, error) {
	id, err := randomName("")
	if err != nil {
		return "", errCatalogue
	}
	err = c.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='acquiring' WHERE episode_id=? AND phase='pending' AND ordinal IS NOT NULL AND current_locator IS NOT NULL AND locator_source_generation=? AND error_code IS NULL AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND `+locatorEligibilitySQL("episodes", "p")+` AND p.source_generation=? AND p.generation=? AND p.paused=0 AND p.held_reason IS NULL AND NOT `+mediaProtectionIncompleteSQL+`)`, episode, source, source, generation)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename,final_name) VALUES(?,?,'acquire','acquiring',?,?,?,(SELECT exact_name FROM path_claims WHERE episode_id=?))`, id, episode, source, generation, id+".mp3", episode)
		if err != nil {
			return err
		}
		return tripAcquisition(fault, "before-acquiring-commit")
	})
	if err != nil {
		return "", err
	}
	if e := tripAcquisition(fault, "after-acquiring-commit"); e != nil {
		return id, e
	}
	return id, nil
}

// Finish recording ownership of a scratch inode already created by this
// live writer, even if its transfer was cancelled. This short transaction
// does not authorize further I/O or publication. A real crash or uncertain
// commit still leaves recovery to the durable intent and physical evidence.
func recordScratchIdentity(ctx context.Context, c *catalogue, record func(context.Context, *sql.Tx) error) error {
	durable := recording(ctx)
	return c.write(durable, func(tx *sql.Tx) error { return record(durable, tx) })
}

func createAcquisitionStageWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (*os.File, error) {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.kind != "acquire" || v.phase != "acquiring" || v.hold != "" || v.stageID.inode != "" {
		return nil, unlessBusy(e, errAcquisitionHeld)
	}
	if e = tripAcquisition(fault, "before-stage-create"); e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	f, e := openRegularAt(r.staging, v.stage, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return nil, errAcquisitionHeld
	}
	fail := func(e error) (*os.File, error) { _ = f.Close(); return nil, e }
	if e = tripAcquisition(fault, "after-stage-create"); e != nil {
		return fail(e)
	}
	st, e := inspectIntentFile(r.staging, v.stage)
	if e != nil || st == nil {
		return fail(errAcquisitionHeld)
	}
	defer st.close()
	a, e := f.Stat()
	b, eb := st.file.Stat()
	if e != nil || eb != nil || !os.SameFile(a, b) || st.links != 1 || st.mode != 0600 {
		return fail(errAcquisitionHeld)
	}
	e = recordScratchIdentity(ctx, r.catalogue, func(ctx context.Context, tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET stage_mount=?,stage_device=?,stage_inode=? WHERE txn_id=? AND kind='acquire' AND phase='acquiring' AND stage_inode IS NULL AND held_reason IS NULL`, st.id.mount, st.id.device, st.id.inode, id)); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-stage-record-commit")
	})
	if e != nil {
		return fail(e)
	}
	if e = tripAcquisition(fault, "after-stage-record-commit"); e != nil {
		return fail(e)
	}
	if e = ctx.Err(); e != nil {
		return fail(e)
	}
	return f, nil
}

func claimStem(s string) string { return foldName(strings.TrimSuffix(s, filepath.Ext(s))) }

// Scan directory inventory in bounded pages. Exact existing final is allowed only for
// reconciliation, never for a new link; case/stem aliases always hold.
func checkFinalNames(ctx context.Context, dir *os.File, name string, allowExact bool) error {
	if !visibleComponent(name) {
		return errUnsafePath
	}
	d, e := openArchiveDir(anchorDir(dir))
	if e != nil {
		return e
	}
	defer d.Close()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		es, e := d.ReadDir(256)
		for _, x := range es {
			n := x.Name()
			if allowExact && n == name {
				continue
			}
			if inventoryComparisonKey(n) == foldName(name) || inventoryStemKey(n) == claimStem(name) {
				return errOccupied
			}
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return errInspectionUncertain
		}
	}
}

func holdAcquisition(ctx context.Context, c *catalogue, v acquisitionIntent, reason string) error {
	e := c.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason=? WHERE txn_id=? AND kind='acquire'`, reason, v.id)); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase='archived' THEN phase ELSE 'held' END,error_code=? WHERE episode_id=?`, reason, v.episode))
	})
	if e != nil {
		return e
	}
	return errAcquisitionHeld
}

// The publication writer owns this stage inode (no path replacement).
// Require the original digest and qualified, byte-identical stage before
// reserving the immutable final name. No alternate name after reservation.
func prepareQualifiedAcquisition(ctx context.Context, r *archiveRoots, id, name, raw string, q qualifiedMedia, fault acquisitionFault) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.kind != "acquire" || v.phase != "acquiring" || v.hold != "" || v.podcastHold != "" || v.source != v.currentSource || v.generation != v.currentGeneration || v.final != "" && v.final != name {
		return unlessBusy(e, errAcquisitionHeld)
	}
	if v.rawID.inode != "" || pathExistsAt(r.staging, id+".raw") {
		return errAcquisitionHeld
	}
	if !safeComponent(name) || !validQualifiedMedia(q.format, name) || (v.final == "" && len(name) > 180) {
		return errAcquisitionHeld
	}
	if e = checkFolderName(ctx, r.media, v.folder); e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "folder-name-ambiguous")
	}
	dir, e := r.openMediaDirectory(v.folder)
	if e != nil {
		return e
	}
	defer dir.Close()
	if e = checkFinalNames(ctx, dir, name, false); e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "occupied-or-conflicting-name")
	}
	if q.protected {

		private, e := protectedDirectory(ctx, r, v.podcast, true)
		if e != nil {
			return e
		}
		defer private.Close()
		if e = checkFinalNames(ctx, private, name, false); e != nil {
			return e
		}
	}
	st, e := inspectIntentFile(r.staging, v.stage)
	if e != nil || !st.matches(v.stageID) || st.links != 1 {
		st.close()
		return holdAcquisition(ctx, r.catalogue, v, "stage-identity-uncertain")
	}
	defer st.close()
	if e = tripAcquisition(fault, "before-final-chmod"); e != nil {
		return e
	}
	if st.file.Chmod(os.FileMode(r.permissions.fileMode(q.protected))) != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-final-chmod"); e != nil {
		return e
	}
	if st.file.Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-final-file-sync"); e != nil {
		return e
	}
	if r.staging.Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-prepared-staging-sync"); e != nil {
		return e
	}
	// Reopen after chmod/sync, including identity and expected final mode.
	st2, e := inspectIntentFile(r.staging, v.stage)
	if e != nil || !st2.matches(v.stageID) || st2.links != 1 || st2.mode != r.permissions.fileMode(q.protected) {
		st2.close()
		return errAcquisitionHeld
	}
	defer st2.close()
	size := st2.size
	var envelope string
	var before, after unix.Stat_t
	if q.format == "wv" {
		if unix.Fstat(int(st2.file.Fd()), &before) != nil {
			return errAcquisitionHeld
		}
		envelope, e = wavPackEnvelope(ctx, st2.data(), size, false)
		e = st2.verdict(e)
		if q.protected && errors.Is(e, errMediaHeld) {
			// A damaged original is kept without a proof for its correction file.
			envelope, e = "", nil
		}
		if e != nil {
			return e
		}
	}
	hash, e := digestIntentFile(ctx, st2)
	if e != nil {
		return e
	}
	if q.format == "wv" && (unix.Fstat(int(st2.file.Fd()), &after) != nil || !statStable(before, after)) {
		return errAcquisitionHeld
	}
	if hash != raw {
		return errMediaHeld
	}
	if e = tripAcquisition(fault, "before-final-close"); e != nil {
		return e
	}
	if e = st2.file.Close(); e != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-final-close"); e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if v.final == "" {
			// The internal episode identity is not encoded in the filename.
			// Recheck both claim classes at the durable reservation boundary.
			var occupied bool
			if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=? AND (claim_key=? OR stem_key=?) UNION ALL SELECT 1 FROM path_aliases WHERE podcast_id=? AND (claim_key=? OR stem_key=?))`, v.podcast, foldName(name), claimStem(name), v.podcast, foldName(name), claimStem(name)).Scan(&occupied); e != nil {
				return e
			}
			if occupied {
				return errOccupied
			}
			if _, e := tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,episode_id,reason) VALUES(?,?,?,?,?,'owned')`, v.podcast, name, foldName(name), claimStem(name), v.episode); e != nil {
				return e
			}
		}
		if q.selectedAlternate != "" {

			if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO archived_alternate_sources(episode_id,locator,source_generation) SELECT episode_id,locator,source_generation FROM audio_alternates WHERE episode_id=? AND source_generation=? AND generation=? AND locator=?`, v.episode, v.source, v.generation, q.selectedAlternate)); e != nil {
				return e
			}
		}
		if envelope != "" {
			if e := recordWavPackBaseProof(ctx, tx, v, q, hash, envelope); e != nil {
				return e
			}
		}
		if q.protected {
			if _, e := tx.ExecContext(ctx, `INSERT INTO protected_originals(episode_id,reason) VALUES(?,?)`, v.episode, q.protectedReason); e != nil {
				return e
			}
		}
		if e := recordAssessment(ctx, tx, v.episode); e != nil {
			return e
		}
		if e := recordMediaReceipt(ctx, tx, v.episode, hash, q.receipt); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='prepared' WHERE episode_id=? AND phase='acquiring' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.source_generation=? AND p.generation=? AND p.held_reason IS NULL)`, v.episode, v.source, v.generation)); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='prepared',final_name=?,prepared_size=?,prepared_sha256=?,prepared_format=? WHERE txn_id=? AND kind='acquire' AND phase='acquiring' AND held_reason IS NULL`, name, size, hash, q.format, id)); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-prepared-commit")
	})
	if e != nil {
		return e
	}
	return tripAcquisition(fault, "after-prepared-commit")
}

// Fault injection names are also used by restart tests. Errors leave durable
// state at the last completed boundary, rather than rolling back filesystem
// publication by deleting a final file.
type acquisitionFault func(string) error

func tripAcquisition(f acquisitionFault, step string) error {
	if f != nil {
		return f(step)
	}
	return nil
}

// A crash after a private unlink but before this commit is recovered by the
// prepared/no-names branch. The claim and first identity are never released.
func abandonAcquisition(ctx context.Context, c *catalogue, v acquisitionIntent) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='acquire' AND phase=? AND held_reason IS NULL`, v.id, v.phase)); e != nil {
			return e
		}

		if e := forgetAssessment(ctx, tx, v.episode); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `DELETE FROM media_receipts WHERE episode_id=?`, v.episode); e != nil {
			return e
		}

		if _, e := tx.ExecContext(ctx, `DELETE FROM archived_alternate_sources WHERE episode_id=?`, v.episode); e != nil {
			return e
		}

		if _, e := tx.ExecContext(ctx, `DELETE FROM wavpack_base_proofs WHERE episode_id=?`, v.episode); e != nil {
			return e
		}

		if v.protected {
			if _, e := tx.ExecContext(ctx, `DELETE FROM protected_originals WHERE episode_id=?`, v.episode); e != nil {
				return e
			}
		}
		phase := "pending"
		var reason any
		if v.source != v.currentSource || v.generation != v.currentGeneration {
			phase = "held"

			reason = "stale-generation"

		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase=?,error_code=? WHERE episode_id=? AND phase=?`, phase, reason, v.episode, v.phase))
	})
}

func finishAcquisition(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if _, e = acquisitionRecoveryPhase(v.kind, v.phase); e != nil {
		return e
	}
	if v.hold != "" {
		return errAcquisitionHeld
	}
	if v.podcastHold != "" {
		return holdAcquisition(ctx, r.catalogue, v, "podcast-held")
	}
	if e = checkFolderName(ctx, r.media, v.folder); e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "folder-name-ambiguous")
	}
	dir, e := acquisitionDirectory(ctx, r, v)
	if e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "folder-unavailable")
	}
	defer dir.Close()
	hold := func(reason string) error { return holdAcquisition(ctx, r.catalogue, v, reason) }
	stage, e := inspectIntentFile(r.staging, v.stage)
	if e != nil {
		return hold("stage-unreadable")
	}
	defer stage.close()
	var final *intentFile
	if v.final != "" {
		final, e = inspectIntentFile(dir, v.final)
		if e != nil {
			return hold("final-unreadable")
		}
		defer final.close()
		if e = checkFinalNames(ctx, dir, v.final, final != nil); e != nil {
			return hold("final-name-ambiguous")
		}
	}
	if v.phase == "acquiring" || v.phase == "prepared" && stage == nil && final == nil {
		if v.phase == "acquiring" {
			if e = removeAcquisitionRaw(r, v); e != nil {
				return hold("raw-scratch-uncertain")
			}
		}
		if final != nil {
			return hold("unprepared-final")
		}
		if stage != nil {
			if !stage.scratch(v.stageID) || stage.links != 1 {
				return hold("unknown-partial")
			}
			if e = tripAcquisition(fault, "before-partial-unlink"); e != nil {
				return e
			}
			if unix.Unlinkat(int(r.staging.Fd()), v.stage, 0) != nil {
				return hold("partial-unlink-failed")
			}
		}
		if r.staging.Sync() != nil {
			return errAcquisitionHeld
		}
		return abandonAcquisition(ctx, r.catalogue, v)
	}
	// Both aliases must prove the prepared physical identity, digest, mode and
	// exact link topology. Final-only recovery does not accept equal bytes from
	// a different inode. Unknown extra hardlinks are not ours to unlink.
	valid := func(f *intentFile, links uint64) bool {
		if !f.matches(v.stageID) || f.links != links || f.mode != r.permissions.fileMode(v.protected) || f.size != v.size {
			return false
		}
		h, e := digestIntentFile(ctx, f)
		return e == nil && h == v.hash
	}
	links := uint64(1)
	if stage != nil && final != nil {
		links = 2
	}
	if stage != nil && !valid(stage, links) || final != nil && !valid(final, links) {
		return hold("prepared-identity-or-digest-mismatch")
	}
	if v.phase == "published_cleanup" && final == nil {
		return hold("archived-final-missing")
	}
	if v.phase == "prepared" {

		if final == nil && (v.source != v.currentSource || v.generation != v.currentGeneration) {
			// A pause saved during a download keeps the generation, so that
			// the finished episode is still published.

			// No final publication occurred. The private candidate is proven
			// by the original prepared identity and digest. Abandon it, not
			// the immutable claim, so a fresh scope can acquire later.
			cur, err := inspectIntentFile(r.staging, v.stage)
			if err != nil || !valid(cur, 1) {
				cur.close()
				return hold("prepared-identity-or-digest-mismatch")
			}
			cur.close()
			if err = checkFinalNames(ctx, dir, v.final, false); err != nil {
				return hold("final-name-ambiguous")
			}
			if err = unix.Unlinkat(int(r.staging.Fd()), v.stage, 0); err != nil {
				return hold("cleanup-unlink-failed")
			}
			if err = r.staging.Sync(); err != nil {
				return err
			}
			return abandonAcquisition(ctx, r.catalogue, v)
		}
		if final == nil {
			if stage == nil {
				return hold("prepared-stage-missing")
			}
			if e = checkFolderName(ctx, r.media, v.folder); e != nil {
				return hold("folder-name-ambiguous")
			}
			if e = tripAcquisition(fault, "before-link"); e != nil {
				return e
			}
			if e = unix.Linkat(int(r.staging.Fd()), v.stage, int(dir.Fd()), v.final, 0); e != nil {
				return hold("link-failed")
			}
			if e = tripAcquisition(fault, "after-link"); e != nil {
				return e
			}
			final, e = inspectIntentFile(dir, v.final)
			if e != nil || !valid(final, 2) {
				final.close()
				return hold("linked-final-uncertain")
			}
			defer final.close()
		}
		if e = tripAcquisition(fault, "before-target-sync"); e != nil {
			return e
		}
		if dir.Sync() != nil {
			return errAcquisitionHeld
		}
		if e = tripAcquisition(fault, "after-target-sync"); e != nil {
			return e
		}
		if e = checkFolderName(ctx, r.media, v.folder); e != nil {
			return hold("folder-name-ambiguous")
		}
		if e = tripAcquisition(fault, "before-archive-commit"); e != nil {
			return e
		}
		e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='archived',format=?,final_size=?,final_sha256=?,hash_origin='acquired_final',archived_at=?,verification_status='verified',error_code=NULL,acquisition_failed_at=NULL,acquisition_failures=0,acquisition_failure_state='none' WHERE episode_id=? AND phase='prepared' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.held_reason IS NULL)`, v.format, v.size, v.hash, time.Now().UnixMilli(), v.episode)); e != nil {
				return e
			}
			return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='published_cleanup',final_mount=?,final_device=?,final_inode=? WHERE txn_id=? AND kind='acquire' AND phase='prepared'`, v.stageID.mount, v.stageID.device, v.stageID.inode, id))
		})
		if e != nil {
			return e
		}
		if e = tripAcquisition(fault, "after-archive-commit"); e != nil {
			return e
		}
	}
	// Re-open after commit to prove current alias ownership. Never unlink stage
	// on a merely matching filename; final inode is never touched.
	if stage != nil {
		cur, e := inspectIntentFile(r.staging, v.stage)
		if e != nil || !valid(cur, 2) {
			cur.close()
			return hold("cleanup-stage-uncertain")
		}
		cur.close()
		if e = tripAcquisition(fault, "before-stage-unlink"); e != nil {
			return e
		}
		if unix.Unlinkat(int(r.staging.Fd()), v.stage, 0) != nil {
			return hold("cleanup-unlink-failed")
		}
		if e = tripAcquisition(fault, "after-stage-unlink"); e != nil {
			return e
		}
	}
	if e = tripAcquisition(fault, "before-stage-sync"); e != nil {
		return e
	}
	if r.staging.Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-stage-sync"); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "before-cleanup-commit"); e != nil {
		return e
	}
	var done unix.Stat_t
	stamped := unix.Fstat(int(final.file.Fd()), &done) == nil && done.Nlink == 1
	scan, length := "", int64(0)
	if s, ok := ctx.Value(audioScanKey{}).(*audioScan); ok {
		scan, length = s.recorded, s.length // of exactly these bytes, inspected in this acquisition
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if stamped {
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET final_stamp=nullif(?,''),final_scan=nullif(?,''),final_duration=nullif(?,0) WHERE episode_id=? AND phase='archived' AND final_sha256=?`, fileStamp(done), scan, length, v.episode, v.hash)); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM intents WHERE txn_id=? AND kind='acquire' AND phase='published_cleanup' AND held_reason IS NULL`, id))
	})
	if e != nil {
		return e
	}
	return tripAcquisition(fault, "after-cleanup-commit")
}

// Recover in bounded pages, before scheduling. Holds remain durable and do not
// prevent unrelated episodes from being examined. Repair intents are routed
// to their own recovery protocol, never treated as acquisitions.
func recoverAcquisitions(ctx context.Context, r *archiveRoots) error {
	if e := rebindJournals(ctx, r); e != nil {
		return e
	}
	if e := recoverMediaProtection(ctx, r.catalogue); e != nil {
		return e
	}

	if e := recoverProtectedPromotions(ctx, r); e != nil {
		return e
	}
	if e := recoverArtworkIntents(ctx, r); e != nil {
		return e
	}
	if e := recoverCompanionFiles(ctx, r); e != nil {
		return e
	}
	if e := recoverRecordingRemovals(ctx, r); e != nil {
		if r.catalogue.recoveryRequired() || ctx.Err() != nil {
			return e
		}
	}
	if e := recoverCompanionFileRepairs(ctx, r); e != nil {
		return e
	}
	if e := recoverStagingInventory(ctx, r); e != nil {
		return e
	}

	cursor := ""
	for {
		type entry struct{ id, kind, phase, hold string }
		var page []entry
		err := r.catalogue.read(ctx, func(c *sql.Conn) error {
			rows, e := c.QueryContext(ctx, `SELECT txn_id,kind,phase,coalesce(held_reason,'') FROM intents WHERE txn_id>? ORDER BY txn_id LIMIT 64`, cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var v entry
				if e = rows.Scan(&v.id, &v.kind, &v.phase, &v.hold); e != nil {
					return e
				}
				page = append(page, v)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return recoverStagingInventory(ctx, r)
		}
		for _, v := range page {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cursor = v.id
			if err = reconcileJournal(ctx, r, v.id); err != nil {
				return err
			}
		}
	}
}

func scratchPhase(v acquisitionIntent) bool {
	return v.kind == "acquire" && v.phase == "acquiring" || v.kind == "repair" && v.phase == "repair_preview"
}

// Raw scratch has its own durable physical identity. A crash between the
// exclusive creation and the recording transaction leaves an empty file, see
// scratch.
func createAcquisitionRawWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (*os.File, error) {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || !scratchPhase(v) || v.hold != "" || v.rawID.inode != "" {
		return nil, unlessBusy(e, errAcquisitionHeld)
	}
	name := id + ".raw"
	if e = tripAcquisition(fault, "before-raw-create"); e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	f, e := openRegularAt(r.staging, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return nil, errAcquisitionHeld
	}
	fail := func(e error) (*os.File, error) { _ = f.Close(); return nil, e }
	if e = tripAcquisition(fault, "after-raw-create"); e != nil {
		return fail(e)
	}
	st, e := inspectIntentFile(r.staging, name)
	if e != nil || st == nil {
		return fail(errAcquisitionHeld)
	}
	defer st.close()
	a, e := f.Stat()
	b, eb := st.file.Stat()
	if e != nil || eb != nil || !os.SameFile(a, b) || st.links != 1 || st.mode != 0600 {
		return fail(errAcquisitionHeld)
	}
	if e = recordScratchIdentity(ctx, r.catalogue, func(ctx context.Context, tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET raw_mount=?,raw_device=?,raw_inode=? WHERE txn_id=? AND ((kind='acquire' AND phase='acquiring') OR (kind='repair' AND phase='repair_preview' AND repair_source_kind='upstream')) AND raw_inode IS NULL AND held_reason IS NULL`, st.id.mount, st.id.device, st.id.inode, id)); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-raw-record-commit")
	}); e != nil {
		return fail(e)
	}
	if e = tripAcquisition(fault, "after-raw-record-commit"); e != nil {
		return fail(e)
	}
	if e = ctx.Err(); e != nil {
		return fail(e)
	}
	return f, nil
}
func removeAcquisitionRaw(r *archiveRoots, v acquisitionIntent) error {
	return removeAcquisitionRawWithFault(r, v, nil)
}
func removeAcquisitionRawWithFault(r *archiveRoots, v acquisitionIntent, fault acquisitionFault) error {
	name := v.id + ".raw"
	f, e := inspectIntentFile(r.staging, name)
	if e != nil {
		return errAcquisitionHeld
	}
	defer f.close()
	if f != nil {
		if !f.scratch(v.rawID) || f.links != 1 || f.mode != 0600 {
			return errAcquisitionHeld
		}
		if e = tripAcquisition(fault, "before-raw-unlink"); e != nil {
			return e
		}
		if unix.Unlinkat(int(r.staging.Fd()), name, 0) != nil {
			return errAcquisitionHeld
		}
		if e = tripAcquisition(fault, "after-raw-unlink"); e != nil {
			return e
		}
	}
	if r.staging.Sync() != nil {
		return errAcquisitionHeld
	}
	return tripAcquisition(fault, "after-raw-dir-sync")
}
func clearAcquisitionRawWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || (v.kind != "acquire" || v.phase != "acquiring") || v.hold != "" {
		return unlessBusy(e, errAcquisitionHeld)
	}
	if e = removeAcquisitionRawWithFault(r, v, fault); e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET raw_mount=NULL,raw_device=NULL,raw_inode=NULL WHERE txn_id=? AND kind='acquire' AND phase='acquiring'`, id)); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-raw-clear-commit")
	})
	if e != nil {
		return e
	}
	return tripAcquisition(fault, "after-raw-clear-commit")
}

// Inventory current unknown scratch. Preserve unresolved intent evidence and
// never remove physical files. Retire a reservation for an absent, unreferenced
// name only after a complete stable inventory.
// Exact journal inspections still protect every mutation if a complete
// bounded staging enumeration is temporarily unavailable. Do not clear any
// reservations in that case, and let subsequent passes retry the inventory.
func recoverStagingInventory(ctx context.Context, r *archiveRoots) error {
	e := inventoryStagingHolds(ctx, r)
	if errors.Is(e, errInspectionUncertain) || errors.Is(e, errBudget) {
		slog.Warn("unfinished downloads could not be listed completely", "reason", failureReason(e))
		return nil
	}
	return e
}

func inventoryStagingHolds(ctx context.Context, r *archiveRoots) (result error) {
	defer func() { r.stagingInventoryIncomplete.Store(result != nil) }()
	d, e := openArchiveDir(anchorDir(r.staging))
	if e != nil {
		return e
	}
	defer d.Close()
	snap, e := snapshotDirectory(ctx, d)
	if e != nil {
		return e
	}
	defer snap.close()
	db, e := newScratchIndex(ctx, `CREATE TABLE known(name TEXT PRIMARY KEY,mount TEXT NOT NULL,device TEXT NOT NULL,inode TEXT NOT NULL,alt_mount TEXT NOT NULL,alt_device TEXT NOT NULL,alt_inode TEXT NOT NULL) WITHOUT ROWID;`)
	if e != nil {
		return e
	}
	defer db.Close()
	t, e := db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer t.Rollback()
	put := func(name string, id, alt intentIdentity) error {
		_, e := t.ExecContext(ctx, `INSERT INTO known VALUES(?,?,?,?,?,?,?)`, name, id.mount, id.device, id.inode, alt.mount, alt.device, alt.inode)
		return e
	}
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT staged_basename,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),txn_id,coalesce(raw_mount,''),coalesce(raw_device,''),coalesce(raw_inode,''),kind,phase,coalesce(repair_mode,''),coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,'') FROM intents`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var name, id, kind, phase, mode string
			var stage, raw, old, alt intentIdentity
			if e = rows.Scan(&name, &stage.mount, &stage.device, &stage.inode, &id, &raw.mount, &raw.device, &raw.inode, &kind, &phase, &mode, &old.mount, &old.device, &old.inode); e != nil {
				return e
			}
			if kind == "repair" && repairDamaged(mode) && phase == "repair_approved" {
				alt = old
			}
			if kind == "repair" && repairDamaged(mode) && (phase == "repair_exchanged" || phase == "published_cleanup") {
				stage = old
			}
			if stage.inode != "" || phase == "acquiring" {
				if e = put(name, stage, alt); e != nil {
					return e
				}
			}
			if raw.inode != "" || phase == "acquiring" {
				if e = put(id+".raw", raw, intentIdentity{}); e != nil {
					return e
				}
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		rows.Close()
		load := func(query string) error {
			rows, e := q.QueryContext(ctx, query)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var name string
				var id intentIdentity
				if e = rows.Scan(&name, &id.mount, &id.device, &id.inode); e != nil {
					return e
				}
				if e = put(name, id, intentIdentity{}); e != nil {
					return e
				}
			}
			return rows.Err()
		}

		if e = load(`SELECT staged_basename,stage_mount,stage_device,stage_inode FROM artwork_intents WHERE stage_inode IS NOT NULL`); e != nil {
			return e
		}

		if e = load(`SELECT stage,stage_mount,stage_device,stage_inode FROM companion_file_intents WHERE stage_inode IS NOT NULL`); e != nil {
			return e
		}

		rs, e := q.QueryContext(ctx, `SELECT txn_id,phase,stage_mount,stage_device,stage_inode,coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,'') FROM companion_file_repairs WHERE stage_inode IS NOT NULL`)
		if e != nil {
			return e
		}
		defer rs.Close()
		for rs.Next() {
			var id, phase string
			var stage, old, alt intentIdentity
			if e = rs.Scan(&id, &phase, &stage.mount, &stage.device, &stage.inode, &old.mount, &old.device, &old.inode); e != nil {
				return e
			}
			if old.inode != "" && phase == "approved" {
				alt = old
			}
			if old.inode != "" && phase == "cleanup" {
				stage = old
			}
			if e = put(companionRepairStage(id), stage, alt); e != nil {
				return e
			}
		}
		return rs.Err()
	})
	if e != nil {
		return e
	}
	if e = t.Commit(); e != nil {
		return e
	}
	var count int64
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		batch := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer batch.close()
		lookupKnown, e := db.PrepareContext(ctx, `SELECT mount,device,inode,alt_mount,alt_device,alt_inode FROM known WHERE name=?`)
		if e != nil {
			return e
		}
		defer lookupKnown.Close()
		if e := pruneDirectoryRecords(ctx, tx, snap, `SELECT basename FROM staging_holds WHERE basename>? ORDER BY basename LIMIT 512`, nil, false, func(name string) error {
			_, e := batch.ExecContext(ctx, `DELETE FROM staging_holds WHERE basename=?`, name)
			return e
		}); e != nil {
			return e
		}
		if e := snap.each(ctx, func(entry directoryRecord) error {
			name := inventoryName(entry.Name())
			var id, alt intentIdentity
			e := lookupKnown.QueryRowContext(ctx, name).Scan(&id.mount, &id.device, &id.inode, &alt.mount, &alt.device, &alt.inode)
			if e == nil {
				f, ie := inspectIntentFile(r.staging, name)
				matches := ie == nil && (f.scratch(id) || f.matches(alt))
				f.close()
				if errors.Is(ie, errInspectionUncertain) {
					return nil
				}
				if matches {
					_, e = batch.ExecContext(ctx, `DELETE FROM staging_holds WHERE basename=?`, name)
					return e
				}
			} else if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			_, e = batch.ExecContext(ctx, `INSERT INTO staging_holds(basename,reason) VALUES(?,'unknown-scratch') ON CONFLICT DO NOTHING`, name)
			return e
		}); e != nil {
			return e
		}
		if !snap.stable(d) || !snap.stable(r.staging) {
			return errInspectionUncertain
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM staging_holds`).Scan(&count)
	})
	if e != nil {
		return e
	}
	if count > 0 {
		slog.Warn("unknown files among the unfinished downloads were left alone", "count", count)
	}
	return nil
}
