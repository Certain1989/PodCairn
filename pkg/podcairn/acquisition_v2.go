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
	file  *os.File
	id    intentIdentity
	size  int64
	links uint64
	mode  uint32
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
	if s.Mode&unix.S_IFMT != unix.S_IFREG || s.Nlink < 1 || s.Nlink > 2 || s.Uid != uint32(os.Geteuid()) {
		_ = f.Close()
		return nil, errUnsafePath
	}
	return &intentFile{f, intentIdentity{strconv.FormatUint(m, 10), strconv.FormatUint(uint64(s.Dev), 10), strconv.FormatUint(s.Ino, 10)}, s.Size, uint64(s.Nlink), s.Mode & 07777}, nil
}
func (f *intentFile) close() {
	if f != nil {
		_ = f.file.Close()
	}
}
func (f *intentFile) matches(id intentIdentity) bool { return f != nil && id.inode != "" && f.id == id }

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
	if unix.Fstat(int(f.file.Fd()), &a) != nil {
		return "", errAcquisitionHeld
	}
	h := sha256.New()
	r := io.NewSectionReader(f.file, 0, f.size)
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
	if read != f.size || unix.Fstat(int(f.file.Fd()), &b) != nil || a.Dev != b.Dev || a.Ino != b.Ino || a.Size != f.size || a.Size != b.Size || a.Mtim != b.Mtim || a.Ctim != b.Ctim || a.Nlink != b.Nlink || a.Mode != b.Mode {
		return "", errAcquisitionHeld
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

type acquisitionIntent struct {
	id, episode, podcast, folder, kind, phase, stage, final, hash, raw, format, tag, hold, episodePhase string
	stageID, rawID                                                                                      intentIdentity
	size, source, generation                                                                            int64
	currentSource, currentGeneration                                                                    int64
	paused, protected                                                                                   bool
	podcastHold                                                                                         string
}

func loadAcquisitionIntent(ctx context.Context, c *catalogue, id string) (acquisitionIntent, error) {
	var v acquisitionIntent
	err := c.read(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `SELECT i.txn_id,i.episode_id,e.podcast_id,p.folder_name,i.kind,i.phase,i.staged_basename,coalesce(i.final_name,''),coalesce(i.prepared_sha256,''),coalesce(i.raw_sha256,''),coalesce(i.prepared_format,''),coalesce(i.prepared_tag_status,''),coalesce(i.held_reason,''),e.phase,coalesce(i.stage_mount,''),coalesce(i.stage_device,''),coalesce(i.stage_inode,''),coalesce(i.raw_mount,''),coalesce(i.raw_device,''),coalesce(i.raw_inode,''),coalesce(i.prepared_size,0),i.source_generation,i.generation,p.source_generation,p.generation,p.paused,coalesce(p.held_reason,'') FROM intents i JOIN episodes e ON e.episode_id=i.episode_id JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE i.txn_id=?`, id).Scan(&v.id, &v.episode, &v.podcast, &v.folder, &v.kind, &v.phase, &v.stage, &v.final, &v.hash, &v.raw, &v.format, &v.tag, &v.hold, &v.episodePhase, &v.stageID.mount, &v.stageID.device, &v.stageID.inode, &v.rawID.mount, &v.rawID.device, &v.rawID.inode, &v.size, &v.source, &v.generation, &v.currentSource, &v.currentGeneration, &v.paused, &v.podcastHold)
		if e != nil {
			return e
		}
		if c.version >= 4 {
			return conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=?)`, v.episode).Scan(&v.protected)
		}
		return nil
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
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='acquiring' WHERE episode_id=? AND phase='pending' AND ordinal IS NOT NULL AND current_locator IS NOT NULL AND locator_source_generation=? AND error_code IS NULL AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND `+locatorEligibilitySQL(c.version, "episodes", "p")+` AND p.source_generation=? AND p.generation=? AND p.paused=0 AND p.held_reason IS NULL AND ((SELECT user_version FROM pragma_user_version)>=4 OR (p.metadata_history_unknown=0 AND p.index_history_unknown=0)) AND NOT `+mediaProtectionIncompleteSQL+` AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM episodes u WHERE u.podcast_id=p.podcast_id AND u.locator_history_unknown=1)))`, episode, source, source, generation)); err != nil {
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

// Record physical ownership immediately after exclusive create, before writes.
// A crash in the gap intentionally leaves an unknown file, not a cleanup target.
func createAcquisitionStage(ctx context.Context, r *archiveRoots, id string) (*os.File, error) {
	return createAcquisitionStageWithFault(ctx, r, id, nil)
}
func createAcquisitionStageWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (*os.File, error) {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.kind != "acquire" || v.phase != "acquiring" || v.hold != "" || v.stageID.inode != "" {
		return nil, errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "before-stage-create"); e != nil {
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
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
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
	return f, nil
}

func claimStem(s string) string { return foldName(strings.TrimSuffix(s, filepath.Ext(s))) }

// Scan bounded directory inventory. Exact existing final is allowed only for
// reconciliation, never for a new link; case/stem aliases always hold.
func checkFinalNames(ctx context.Context, dir *os.File, name string, allowExact bool) error {
	if !safeComponent(name) {
		return errUnsafePath
	}
	d, e := openArchiveDir(anchorDir(dir))
	if e != nil {
		return e
	}
	defer d.Close()
	scanned := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if scanned >= maxDirectoryEntries {
			return errBudget
		}
		es, e := d.ReadDir(min(256, maxDirectoryEntries-scanned))
		scanned += len(es)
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
			return errUnsafePath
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

// The tagger owns this stage inode (no path replacement). This function is
// called only after successful bounded stream, raw digest and tag readback.
// Reserve an immutable name before preparation; no alternate name after a
// reservation. The prepared digest is of the synced final bytes, not the raw.
func prepareAcquisition(ctx context.Context, r *archiveRoots, id, name, raw string) error {
	return prepareAcquisitionWithFault(ctx, r, id, name, raw, nil)
}
func prepareAcquisitionWithFault(ctx context.Context, r *archiveRoots, id, name, raw string, fault acquisitionFault) error {
	q := mediaForFormat("mp3")
	q.tagStatus = "verified"
	return prepareQualifiedAcquisition(ctx, r, id, name, raw, q, fault)
}
func prepareQualifiedAcquisition(ctx context.Context, r *archiveRoots, id, name, raw string, q qualifiedMedia, fault acquisitionFault) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.kind != "acquire" || v.phase != "acquiring" || v.hold != "" || v.podcastHold != "" || v.paused || v.source != v.currentSource || v.generation != v.currentGeneration || v.final != "" && v.final != name {
		return errAcquisitionHeld
	}
	if v.rawID.inode != "" || pathExistsAt(r.staging, id+".raw") {
		return errAcquisitionHeld
	}
	if !safeComponent(name) || !validQualifiedMedia(q.format, q.tagStatus, name) || (v.final == "" && len(name) > 180) {
		return errAcquisitionHeld
	}
	if e = checkFolderName(ctx, r.media, v.folder); e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "folder-name-ambiguous")
	}
	dir, e := openChildDir(r.media, v.folder)
	if e != nil {
		return e
	}
	defer dir.Close()
	if e = checkFinalNames(ctx, dir, name, false); e != nil {
		return holdAcquisition(ctx, r.catalogue, v, "occupied-or-conflicting-name")
	}
	if q.protected {
		if r.catalogue.version < 4 {
			return errMediaHeld
		}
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
	if st.file.Chmod(0640) != nil {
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
	if e != nil || !st2.matches(v.stageID) || st2.links != 1 || st2.mode != 0640 {
		st2.close()
		return errAcquisitionHeld
	}
	defer st2.close()
	size := st2.size
	var envelope string
	var before, after unix.Stat_t
	if r.catalogue.version >= 10 && q.format == "wv" {
		if unix.Fstat(int(st2.file.Fd()), &before) != nil {
			return errAcquisitionHeld
		}
		envelope, e = wavPackEnvelope(ctx, st2.file, size, false)
		if e != nil {
			return e
		}
	}
	hash, e := digestIntentFile(ctx, st2)
	if e != nil {
		return e
	}
	if r.catalogue.version >= 10 && q.format == "wv" && (unix.Fstat(int(st2.file.Fd()), &after) != nil || !statStable(before, after)) {
		return errAcquisitionHeld
	}
	if q.tagStatus == "passthrough" && hash != raw {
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
			if r.catalogue.version < 4 {
				return errAcquisitionHeld
			}
			if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO archived_alternate_sources SELECT episode_id,locator,source_generation FROM audio_alternates WHERE episode_id=? AND source_generation=? AND generation=? AND locator=?`, v.episode, v.source, v.generation, q.selectedAlternate)); e != nil {
				return e
			}
		}
		if r.catalogue.version >= 10 && envelope != "" {
			if e := recordWavPackBaseProof(ctx, tx, v, q, hash, envelope); e != nil {
				return e
			}
		}
		if q.protected {
			if _, e := tx.ExecContext(ctx, `INSERT INTO protected_originals(episode_id,reason) VALUES(?,?)`, v.episode, q.protectedReason); e != nil {
				return e
			}
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='prepared' WHERE episode_id=? AND phase='acquiring' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.source_generation=? AND p.generation=? AND p.paused=0 AND p.held_reason IS NULL)`, v.episode, v.source, v.generation)); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='prepared',final_name=?,prepared_size=?,prepared_sha256=?,prepared_format=?,prepared_tag_status=?,raw_sha256=? WHERE txn_id=? AND kind='acquire' AND phase='acquiring' AND held_reason IS NULL`, name, size, hash, q.format, q.tagStatus, raw, id)); e != nil {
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
		if c.version >= 4 {
			if _, e := tx.ExecContext(ctx, `DELETE FROM archived_alternate_sources WHERE episode_id=?`, v.episode); e != nil {
				return e
			}
		}
		if c.version >= 10 {
			if _, e := tx.ExecContext(ctx, `DELETE FROM wavpack_base_proofs WHERE episode_id=?`, v.episode); e != nil {
				return e
			}
		}
		if v.protected {
			if _, e := tx.ExecContext(ctx, `DELETE FROM protected_originals WHERE episode_id=?`, v.episode); e != nil {
				return e
			}
		}
		phase := "pending"
		var reason any
		if v.source != v.currentSource || v.generation != v.currentGeneration || v.paused {
			phase = "held"
			if c.version >= 4 {
				reason = "stale-generation"
			}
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
			if !stage.matches(v.stageID) || stage.links != 1 {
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
		if !f.matches(v.stageID) || f.links != links || f.mode != 0640 || f.size != v.size {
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
		if r.catalogue.version < 4 && (v.paused || v.source != v.currentSource || v.generation != v.currentGeneration) {
			return hold("stale-generation")
		}
		if final == nil && (v.paused || v.source != v.currentSource || v.generation != v.currentGeneration) {
			if r.catalogue.version < 4 {
				return hold("stale-generation")
			}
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
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='archived',format=?,tag_status=?,raw_sha256=?,final_size=?,final_sha256=?,hash_origin='acquired_final',verification_status='verified',error_code=NULL WHERE episode_id=? AND phase='prepared' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.held_reason IS NULL AND ( (SELECT user_version FROM pragma_user_version)>=4 OR (p.source_generation=? AND p.generation=? AND p.paused=0)))`, v.format, v.tag, v.raw, v.size, v.hash, v.episode, v.source, v.generation)); e != nil {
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
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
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
	if e := recoverMediaProtection(ctx, r.catalogue); e != nil {
		return e
	}
	if r.catalogue.version >= 4 {
		if e := recoverProtectedPromotions(ctx, r); e != nil {
			return e
		}
		if e := recoverArtworkIntents(ctx, r); e != nil {
			return e
		}
		if e := recoverCompanionFiles(ctx, r); e != nil {
			return e
		}
		if e := recoverCompanionFileRepairs(ctx, r); e != nil {
			return e
		}
		if e := recoverStagingInventory(ctx, r); e != nil {
			return e
		}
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

// Raw scratch has its own durable physical identity. A crash between the
// exclusive creation and the recording transaction leaves an unknown file,
// which is deliberately held rather than unlinked.
func createAcquisitionRaw(ctx context.Context, r *archiveRoots, id string) (*os.File, error) {
	return createAcquisitionRawWithFault(ctx, r, id, nil)
}
func scratchPhase(v acquisitionIntent) bool {
	return v.kind == "acquire" && v.phase == "acquiring" || v.kind == "repair" && v.phase == "repair_preview"
}

func createAcquisitionRawWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (*os.File, error) {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || !scratchPhase(v) || v.hold != "" || v.rawID.inode != "" {
		return nil, errAcquisitionHeld
	}
	name := id + ".raw"
	if e = tripAcquisition(fault, "before-raw-create"); e != nil {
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
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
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
		if !f.matches(v.rawID) || f.links != 1 || f.mode != 0600 {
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
func clearAcquisitionRaw(ctx context.Context, r *archiveRoots, id string) error {
	return clearAcquisitionRawWithFault(ctx, r, id, nil)
}
func clearAcquisitionRawWithFault(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) error {
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || (v.kind != "acquire" || v.phase != "acquiring") || v.hold != "" {
		return errAcquisitionHeld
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
	if errors.Is(e, errDirectoryInventoryBudget) {
		slog.Warn("staging inventory incomplete", "reason", "entry-limit")
		return nil
	}
	return e
}

func inventoryStagingHolds(ctx context.Context, r *archiveRoots) (result error) {
	// In-memory diagnostics reflect the current bound directory. Restart
	// inventories reconstruct this evidence without writing per-attempt rows.
	defer func() {
		if result == nil {
			r.stagingInventoryIncomplete.Store(false)
		} else if errors.Is(result, errDirectoryInventoryBudget) {
			r.stagingInventoryIncomplete.Store(true)
		}
	}()
	d, e := openArchiveDir(anchorDir(r.staging))
	if e != nil {
		return e
	}
	defer d.Close()
	var before, after unix.Stat_t
	if unix.Fstat(int(d.Fd()), &before) != nil {
		return errInspectionUncertain
	}
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF {
		return errInspectionUncertain
	}
	if len(entries) > maxDirectoryEntries {
		if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
		return errDirectoryInventoryBudget
	}
	known := map[string]intentIdentity{}
	alternative := map[string]intentIdentity{}
	recorded := map[string]bool{}
	e = r.catalogue.read(ctx, func(conn *sql.Conn) error {
		rows, e := conn.QueryContext(ctx, `SELECT staged_basename,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),txn_id,coalesce(raw_mount,''),coalesce(raw_device,''),coalesce(raw_inode,''),kind,phase,coalesce(repair_mode,''),coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,'') FROM intents LIMIT ?`, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
			if n > maxDirectoryEntries {
				return errBudget
			}
			var name, id, kind, phase, mode string
			var stage, raw, old intentIdentity
			if e = rows.Scan(&name, &stage.mount, &stage.device, &stage.inode, &id, &raw.mount, &raw.device, &raw.inode, &kind, &phase, &mode, &old.mount, &old.device, &old.inode); e != nil {
				return e
			}
			if kind == "repair" && repairDamaged(mode) && phase == "repair_approved" {
				alternative[name] = old
			}
			if kind == "repair" && repairDamaged(mode) && (phase == "repair_exchanged" || phase == "published_cleanup") {
				stage = old
			}
			if stage.inode != "" {
				known[name] = stage
			}
			if raw.inode != "" {
				known[id+".raw"] = raw
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if e = rows.Close(); e != nil {
			return e
		}
		if r.catalogue.version >= 4 {
			rows, e = conn.QueryContext(ctx, `SELECT staged_basename,stage_mount,stage_device,stage_inode FROM artwork_intents WHERE stage_inode IS NOT NULL LIMIT ?`, maxDirectoryEntries+1)
			if e != nil {
				return e
			}
			n := 0
			for rows.Next() {
				n++
				if n > maxDirectoryEntries {
					rows.Close()
					return errBudget
				}
				var name string
				var id intentIdentity
				if e = rows.Scan(&name, &id.mount, &id.device, &id.inode); e != nil {
					rows.Close()
					return e
				}
				known[name] = id
			}
			if e = rows.Err(); e != nil {
				rows.Close()
				return e
			}
			if e = rows.Close(); e != nil {
				return e
			}
		}
		if r.catalogue.version >= 8 {
			rows, e = conn.QueryContext(ctx, `SELECT stage,stage_mount,stage_device,stage_inode FROM companion_file_intents WHERE stage_inode IS NOT NULL LIMIT ?`, maxDirectoryEntries+1)
			if e != nil {
				return e
			}
			for rows.Next() {
				var name string
				var id intentIdentity
				if e = rows.Scan(&name, &id.mount, &id.device, &id.inode); e != nil {
					rows.Close()
					return e
				}
				known[name] = id
				if len(known) > maxDirectoryEntries {
					rows.Close()
					return errBudget
				}
			}
			if e = rows.Err(); e != nil {
				rows.Close()
				return e
			}
			if e = rows.Close(); e != nil {
				return e
			}
		}
		if r.catalogue.version >= 9 {
			rows, e = conn.QueryContext(ctx, `SELECT txn_id,phase,stage_mount,stage_device,stage_inode,coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,'') FROM companion_file_repairs WHERE stage_inode IS NOT NULL LIMIT ?`, maxDirectoryEntries+1)
			if e != nil {
				return e
			}
			for rows.Next() {
				var id, phase string
				var stage, old intentIdentity
				if e = rows.Scan(&id, &phase, &stage.mount, &stage.device, &stage.inode, &old.mount, &old.device, &old.inode); e != nil {
					rows.Close()
					return e
				}
				name := companionRepairStage(id)
				if old.inode != "" && phase == "approved" {
					alternative[name] = old
				}
				if old.inode != "" && phase == "cleanup" {
					stage = old
				}
				known[name] = stage
				if len(known) > maxDirectoryEntries {
					rows.Close()
					return errBudget
				}
			}
			if e = rows.Err(); e != nil {
				rows.Close()
				return e
			}
			if e = rows.Close(); e != nil {
				return e
			}
		}
		rows, e = conn.QueryContext(ctx, `SELECT basename FROM staging_holds LIMIT ?`, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if e = rows.Scan(&name); e != nil {
				return e
			}
			recorded[name] = true
			if len(recorded) > maxDirectoryEntries {
				return errBudget
			}
		}
		return rows.Err()
	})
	if e != nil {
		return e
	}
	var unknown, resolved []string
	present := map[string]bool{}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := inventoryName(entry.Name())
		present[name] = true
		if id, ok := known[name]; ok {
			f, e := inspectIntentFile(r.staging, name)
			matches := e == nil && (f.matches(id) || f.matches(alternative[name]))
			f.close()
			// A per-file inspection failure is not evidence of either a
			// match or an unknown file. Preserve existing reservations and
			// let the owning journal record/recheck the operational hold.
			// Stable directory inventory is still required below.
			if errors.Is(e, errInspectionUncertain) {
				continue
			}
			if matches {
				if recorded[name] {
					resolved = append(resolved, name)
				}
				continue
			}
		}
		if !recorded[name] {
			unknown = append(unknown, name)
		}
	}
	for name := range recorded {
		if !present[name] {
			resolved = append(resolved, name)
		}
	}
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	count := len(recorded) + len(unknown) - len(resolved)
	if count > 0 {
		slog.Warn("unknown staging evidence held", "count", count)
	}
	if len(unknown) == 0 && len(resolved) == 0 {
		return nil
	}
	if count > maxDirectoryEntries {
		return errBudget
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, name := range resolved {
			if _, e := tx.ExecContext(ctx, `DELETE FROM staging_holds WHERE basename=?`, name); e != nil {
				return e
			}
		}
		for _, name := range unknown {
			if _, e := tx.ExecContext(ctx, `INSERT INTO staging_holds VALUES(?,'unknown-scratch') ON CONFLICT DO NOTHING`, name); e != nil {
				return e
			}
		}
		return nil
	})
}
