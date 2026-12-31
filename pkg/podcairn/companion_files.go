package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// A streaming transfer is bounded independently of the BLOB/derivative cap.
// This fits within the existing per-pass transfer and verification budgets.
const maxLargeCompanionBytes int64 = 256 << 20
const largeCompanionTimeout = 10 * time.Minute

// Trailers and other versions of an episode are recordings, so a companion
// file that is already owned can be as large as one.
const maxRetainedCompanionBytes = maxEpisodeBytes

func companionFileCeiling(kind string) int64 {
	if kind == audioKind {
		return maxRetainedCompanionBytes
	}
	return maxLargeCompanionBytes
}

func companionFilename(id string) string { return "companion-" + id + ".asset" }

type companionFileIntent struct {
	podcast, declaration, stage, phase, effective, asset, hash string
	representation                                             string
	stageID, dirID                                             intentIdentity
	source, generation, size                                   int64
	restored                                                   bool
	validators                                                 FeedValidators
}

func loadCompanionFileIntent(ctx context.Context, c *catalogue, podcast string) (companionFileIntent, error) {
	v := companionFileIntent{podcast: podcast}
	e := c.read(ctx, func(q *sql.Conn) error {

		if e := q.QueryRowContext(ctx, `SELECT coalesce((SELECT mime FROM companion_intent_mimes WHERE podcast_id=?),'')`, podcast).Scan(&v.representation); e != nil {
			return e
		}

		return q.QueryRowContext(ctx, `SELECT declaration_id,stage,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),dir_mount,dir_device,dir_inode,source_generation,generation,effective,coalesce(asset_id,''),coalesce(sha256,''),coalesce(size,0),phase,restored,etag,last_modified FROM companion_file_intents WHERE podcast_id=?`, podcast).Scan(&v.declaration, &v.stage, &v.stageID.mount, &v.stageID.device, &v.stageID.inode, &v.dirID.mount, &v.dirID.device, &v.dirID.inode, &v.source, &v.generation, &v.effective, &v.asset, &v.hash, &v.size, &v.phase, &v.restored, &v.validators.ETag, &v.validators.LastModified)
	})
	return v, e
}

// Preserve the bounded small-document parser independently of storage.
// Large documents use the bounded streaming parser.
func companionFileChapterReferences(ctx context.Context, f *intentFile) ([]chapterReferences, bool, error) {
	if f.size <= 0 {
		return nil, false, errMediaHeld
	}
	if f.size > maxCompanionBytes {
		return largeChapterReferences(ctx, f)
	}
	b, e := io.ReadAll(backupContextReader{ctx, io.NewSectionReader(f.data(), 0, f.size)})
	if e != nil {
		return nil, false, e
	}
	if int64(len(b)) != f.size {
		return nil, false, errBodyRead
	}
	refs, e := declaredChapterReferences(b)
	return refs, false, e
}

// Qualification of an original is separate from consumer presentation. This
// path accepts qualified encoded transcript material and bounded raster
// images and chapter JSON, not arbitrary opaque payloads.
func qualifyCompanionFileOriginal(ctx context.Context, f *intentFile, kind, mime string) (fault error) {
	defer func() { fault = f.verdict(fault) }()
	defer contained("downloaded extra", errMediaHeld, &fault)
	checking("downloaded extra")
	switch kind {
	case wavPackCorrectionKind:
		_, e := wavPackEnvelope(ctx, f.data(), f.size, true)
		return e
	case "transcript":
		return validateLargeTranscript(ctx, f, mime)
	case "chapters":
		_, _, e := companionFileChapterReferences(ctx, f)
		return e
	case "artwork", "chapter-art", noteImageKind:
		_, e := largeArtwork(ctx, f, false)
		return e
	default:
		return errMediaHeld
	}
}

// servablePicture reports errCover for a picture that can't be sent. The result
// is stored for all files with this digest, so it needs one that is still as it
// was when it was opened, before its digest was checked.
func servablePicture(ctx context.Context, f *intentFile, hash string) error {
	return checkPicture(ctx, pictureServable, hash, errCover, func() error {
		_, e := largeArtwork(ctx, f, true)
		var now unix.Stat_t
		if unix.Fstat(int(f.file.Fd()), &now) != nil || !statStable(f.opened, now) {
			return errInspectionUncertain
		}
		return e
	})
}

// Decode a bounded original using the same serialized raster decoder and
// derivative output limit as ordinary artwork. Raw originals are never served.
func largeArtwork(ctx context.Context, f *intentFile, render bool) (_ []byte, fault error) {
	defer func() { fault = f.verdict(fault) }()
	defer contained("picture file", errCover, &fault)
	checking("picture file")
	// Apps, pages and downloads all need pictures, but only one is decoded at
	// a time. None of them starts over because another was first.
	if e := waitCoverDecode(ctx); e != nil {
		return nil, e
	}
	defer coverDecode.Unlock()
	if !render {
		if isWebP(f.data(), f.size) {
			e := inspectWebPStillReader(ctx, f.data(), f.size)
			if e != nil && ctx.Err() == nil && retainableImage(ctx, f.data(), f.size) {
				return nil, nil
			}
			return nil, e
		}
		cfg, kind, e := image.DecodeConfig(backupContextReader{ctx, io.NewSectionReader(f.data(), 0, f.size)})
		if e == nil && cfg.Width > 0 && cfg.Height > 0 && !coverDimensions(cfg.Width, cfg.Height) && kind != "gif" {
			// Too large to decode here, but a complete original.
			_, e = completeRasterExtent(ctx, io.NewSectionReader(f.data(), 0, f.size), kind)
			return nil, e
		}
		if e != nil && retainableImage(ctx, f.data(), f.size) {
			return nil, ctx.Err()
		}
	}
	im, e := decodeCoverReader(ctx, f.data(), f.size)
	if errors.Is(e, errCoverWork) && !render {
		return nil, nil // Not decoded here either, but complete
	}
	if e != nil {
		return nil, e
	}
	if !render {
		return nil, ctx.Err()
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxCoverBytes}
	if jpeg.Encode(w, coverDerivative(im), &jpeg.Options{Quality: 85}) != nil {
		return nil, errCover
	}
	return buf.Bytes(), ctx.Err()
}

func retainCompanionFileWithLimit(ctx context.Context, r *archiveRoots, a companionAsset, p feedControl, effective string, body io.Reader, length int64, framed bool, closeBody func() error, validators FeedValidators, fault acquisitionFault, limit int64) (result error) {
	if a.kind != "transcript" && a.kind != "artwork" && a.kind != "chapter-art" && a.kind != noteImageKind && a.kind != "chapters" && a.kind != audioKind && a.kind != wavPackCorrectionKind {
		return errMediaHeld
	}
	target, e := protectedDirectory(ctx, r, a.podcast, true)
	if e != nil {
		return e
	}
	defer target.Close()
	dirID, e := directoryIdentity(target)
	if e != nil {
		return e
	}
	stageName, e := randomName("companion-")
	if e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		now, e := loadFeedControl(ctx, tx, a.podcast)
		if e != nil {
			return e
		}
		if !now.current(feedScope{requested: p.locator, source: p.source, generation: p.generation}) || now.hash != p.hash {
			return errAcquisitionHeld
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO companion_file_intents(podcast_id,declaration_id,stage,dir_mount,dir_device,dir_inode,source_generation,generation,effective,phase) VALUES(?,?,?,?,?,?,?,?,?,'receiving')`, a.podcast, a.id, stageName, dirID.mount, dirID.device, dirID.inode, a.source, a.generation, effective)
		if e == nil && a.representation != "" {
			_, e = tx.ExecContext(ctx, `INSERT INTO companion_intent_mimes(podcast_id,mime) VALUES(?,?)`, a.podcast, a.representation)
		}
		return e
	})
	if e != nil {
		return e
	}
	// An orderly stop leaves nothing behind; this runs after the staged file
	// is closed. What cannot be cleaned up now is finished at the next start.
	defer func() {
		if result == nil || ctx.Err() == nil || fault != nil {
			return
		}
		clean := recording(ctx)
		if v, e := loadCompanionFileIntent(clean, r.catalogue, a.podcast); e == nil && v.phase == "receiving" && v.stage == stageName {
			if e = finishCompanionFile(clean, r, a.podcast, nil); e != nil {
				result = errors.Join(result, e)
			}
		}
	}()
	if e = tripAcquisition(fault, "companion-intent"); e != nil {
		return e
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	stage, e := openRegularAt(r.staging, stageName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return e
	}
	defer stage.Close()
	if e = tripAcquisition(fault, "companion-created"); e != nil {
		return e
	}
	f, e := inspectIntentFile(r.staging, stageName)
	if e != nil || f == nil {
		f.close()
		return errAcquisitionHeld
	}
	st, se := stage.Stat()
	fs, fe := f.file.Stat()
	identity := f.id
	valid := se == nil && fe == nil && os.SameFile(st, fs) && f.links == 1 && privateRegular(f.file)
	f.close()
	if !valid {
		return errAcquisitionHeld
	}
	e = recordScratchIdentity(ctx, r.catalogue, func(ctx context.Context, tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_intents SET stage_mount=?,stage_device=?,stage_inode=? WHERE podcast_id=? AND phase='receiving' AND stage_inode IS NULL`, identity.mount, identity.device, identity.inode, a.podcast))
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-identified"); e != nil {
		return e
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	h := sha256.New()
	// Only private staging is written until the file is published. A long
	// recording, or a server that stops answering within a small picture, must
	// not keep the feed or the pages of the podcast waiting.
	reclaim := lendPodcast(a.podcast)
	defer reclaim()
	n, we := io.CopyBuffer(io.MultiWriter(stage, h), io.LimitReader(backupContextReader{ctx, body}, limit+1), make([]byte, 64<<10))
	if closeBody != nil {
		we = errors.Join(we, closeBody())
	}
	if supported := companionFileCeiling(a.kind); n > limit && (limit < supported || a.kind == audioKind) {
		stage.Close()
		return incomingCapacityError(limit, supported)
	}
	if we != nil || n <= 0 || n > limit || length >= 0 && n != length {
		stage.Close()
		return errBodyRead
	}
	if !privateRegular(stage) || stage.Sync() != nil || stage.Close() != nil || r.staging.Sync() != nil {
		return errAcquisitionHeld
	}
	hash := fmt.Sprintf("%x", h.Sum(nil))
	f, e = inspectIntentFile(r.staging, stageName)
	if e != nil || !f.matches(identity) || f.links != 1 || !privateRegular(f.file) || f.size != n {
		f.close()
		return errAcquisitionHeld
	}
	defer f.close()
	var audio companionAudio
	if a.kind == audioKind {
		audio, e = qualifyCompanionAudio(ctx, r, a.podcast, a.locator, stageName, f, framed)
	} else {
		e = qualifyCompanionFileOriginal(ctx, f, a.kind, a.representationMIME())
	}
	if e != nil {
		return e
	}
	reclaim()
	if actual, e := digestIntentFileBounded(ctx, f, companionFileCeiling(a.kind)); e != nil || actual != hash {
		return errAcquisitionHeld
	}
	if pictureKind(a.kind) {
		// The feed asks this of every picture; find out while it is at hand.
		checked := r.withPictureResults(ctx, a.podcast)
		_ = servablePicture(checked, f, hash)
	}
	if e = tripAcquisition(fault, "companion-staged"); e != nil {
		return e
	}
	id, e := newCompanionID()
	if e != nil {
		return e
	}
	// Prefer an existing, owned exact representation. A damaged candidate is
	// never replaced, and its original baseline stays immutable.
	var existing string
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.podcast_id=? AND a.episode_id IS ? AND a.kind=? AND a.mime=? AND a.language=? AND a.parent_id IS ? AND a.sha256=? AND f.size=? AND (a.kind!='chapters' OR a.effective=?)`+companionRepresentationMatch("a")+` ORDER BY a.asset_id LIMIT 1`, a.podcast, dbText(a.episode), a.kind, a.mime, a.language, dbText(a.parent), hash, n, effective, a.representation).Scan(&existing)
	})
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if existing != "" {
		id = existing
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if existing == "" {
			// A random ID is a reservation candidate, never proof of ownership.
			var collision bool
			if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE asset_id=? UNION ALL SELECT 1 FROM companion_file_intents WHERE asset_id=?)`, id, id).Scan(&collision); e != nil {
				return e
			}
			if collision {
				return errAcquisitionHeld
			}
		}
		now, e := loadFeedControl(ctx, tx, a.podcast)
		if e != nil {
			return e
		}
		if !now.current(feedScope{requested: p.locator, source: p.source, generation: p.generation}) || now.hash != p.hash {
			return errAcquisitionHeld
		}
		if effective != a.locator || privateCompanionLocator(a.kind, a.locator) {
			if e = retainPrivateLocators(ctx, tx, a.podcast, map[string]bool{effective: true}); e != nil {
				return e
			}
		}
		if effective != a.locator {
			validators = FeedValidators{}
		}
		if a.kind == audioKind {
			if _, e = tx.ExecContext(ctx, `INSERT INTO companion_intent_audio(podcast_id,format,scan,duration) VALUES(?,?,nullif(?,''),nullif(?,0))`, a.podcast, audio.format, audio.scan, audio.length); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_intents SET asset_id=?,sha256=?,size=?,etag=?,last_modified=?,phase='prepared' WHERE podcast_id=? AND phase='receiving' AND stage_inode=?`, id, hash, n, validators.ETag, validators.LastModified, a.podcast, identity.inode))
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-prepared"); e != nil {
		return e
	}
	return finishCompanionFile(ctx, r, a.podcast, fault)
}

func exactCompanionFile(ctx context.Context, f *intentFile, size int64, hash string) bool {
	if f == nil || f.links != 1 || !privateRegular(f.file) || f.size != size {
		return false
	}
	h, e := digestIntentFileBounded(ctx, f, maxRetainedCompanionBytes)
	return e == nil && h == hash
}

// otherFile is why exactCompanionFile was not true: these are other files, or
// one of them could not be read.
func otherFile(files ...*intentFile) error {
	for _, f := range files {
		if f != nil && f.verdict(nil) != nil {
			return errInspectionUncertain
		}
	}
	return errAcquisitionHeld
}

func finishCompanionFile(ctx context.Context, r *archiveRoots, podcast string, fault acquisitionFault) error {
	v, e := loadCompanionFileIntent(ctx, r.catalogue, podcast)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if v.restored {
		return errAcquisitionHeld
	}
	target, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return e
	}
	defer target.Close()
	id, e := directoryIdentity(target)
	if e != nil || id != v.dirID {
		return errAcquisitionHeld
	}
	stage, e := inspectIntentFile(r.staging, v.stage)
	if e != nil {
		return e
	}
	defer stage.close()
	cancel := func() error {
		if stage != nil {
			if !stage.scratch(v.stageID) || stage.links != 1 || !privateRegular(stage.file) || stage.size > maxRetainedCompanionBytes+1 {
				return errAcquisitionHeld
			}
			if v.phase == "duplicate_cleanup" && !exactCompanionFile(ctx, stage, v.size, v.hash) {
				return otherFile(stage)
			}
			if e := unix.Unlinkat(int(r.staging.Fd()), v.stage, 0); e != nil {
				return e
			}
		}
		if e := r.staging.Sync(); e != nil {
			return e
		}
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_file_intents WHERE podcast_id=? AND phase=? AND restored=0`, podcast, v.phase))
		})
	}
	if v.phase == "receiving" {
		return cancel()
	}
	if v.phase == "duplicate_cleanup" {
		f, e := inspectIntentFile(target, companionFilename(v.asset))
		if e != nil {
			return e
		}
		defer f.close()
		if !exactCompanionFile(ctx, f, v.size, v.hash) {
			return otherFile(f)
		}
		return cancel()
	}
	if v.phase != "prepared" {
		return errCatalogue
	}
	name := companionFilename(v.asset)
	if e = checkFinalNames(ctx, target, name, true); e != nil {
		return e
	}
	final, e := inspectIntentFile(target, name)
	if e != nil {
		return e
	}
	defer final.close()
	var owned bool
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? AND a.asset_id=? AND f.size=? AND a.sha256=?`+companionRepresentationMatch("a")+`)`, podcast, v.asset, v.size, v.hash, v.representation).Scan(&owned)
	})
	if e != nil {
		return e
	}
	if owned {
		if !exactCompanionFile(ctx, final, v.size, v.hash) || !stage.matches(v.stageID) || !exactCompanionFile(ctx, stage, v.size, v.hash) {
			return otherFile(final, stage)
		}
	} else if final == nil {
		if !stage.matches(v.stageID) || !exactCompanionFile(ctx, stage, v.size, v.hash) {
			return otherFile(stage)
		}
		if e = unix.Renameat2(int(r.staging.Fd()), v.stage, int(target.Fd()), name, unix.RENAME_NOREPLACE); e != nil {
			return e
		}
	} else if stage != nil || !final.matches(v.stageID) || !exactCompanionFile(ctx, final, v.size, v.hash) {
		return otherFile(final)
	}
	// Reopen the live protected namespace and verify the exact published file
	// before acknowledging catalogue ownership. A detached directory is not an
	// archive publication.
	live, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return e
	}
	defer live.Close()
	liveID, e := directoryIdentity(live)
	if e != nil || liveID != v.dirID {
		return errAcquisitionHeld
	}
	published, e := inspectIntentFile(live, name)
	if e != nil {
		return e
	}
	defer published.close()
	if !exactCompanionFile(ctx, published, v.size, v.hash) || !owned && !published.matches(v.stageID) {
		return otherFile(published)
	}
	var kind, episode string
	if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT kind,coalesce(episode_id,'') FROM companion_declarations WHERE declaration_id=? AND podcast_id=?`, v.declaration, podcast).Scan(&kind, &episode)
	}); e != nil {
		return e
	}
	var refs []chapterReferences
	var oversize bool
	if kind == "chapters" {
		refs, oversize, e = companionFileChapterReferences(ctx, published)
		if published.verdict(e) != nil || !exactCompanionFile(ctx, published, v.size, v.hash) {
			return otherFile(published)
		}
	}
	var correctionEnvelope string
	if kind == wavPackCorrectionKind {
		correctionEnvelope, e = wavPackEnvelope(ctx, published.data(), published.size, true)
		if published.verdict(e) != nil || !exactCompanionFile(ctx, published, v.size, v.hash) {
			return otherFile(published)
		}
	}
	if e = target.Sync(); e != nil {
		return e
	}
	if e = r.staging.Sync(); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-published"); e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if !owned {
			if _, e := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256,effective,storage_kind) SELECT ?,podcast_id,episode_id,kind,locator,mime,language,parent_id,?,?,'retained',NULL,?,?,'file' FROM companion_declarations WHERE declaration_id=?`, v.asset, v.source, v.generation, v.hash, v.effective, v.declaration); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, v.asset, v.size); e != nil {
				return e
			}
			if kind == audioKind {
				if e := recordCompanionAudio(ctx, tx, podcast, v.asset, published); e != nil {
					return e
				}
			}
			if v.representation != "" {
				if _, e := tx.ExecContext(ctx, `INSERT INTO companion_representation_mimes(asset_id,mime) VALUES(?,?)`, v.asset, v.representation); e != nil {
					return e
				}
			}
		}
		if e := recordCompanionObservation(ctx, tx, podcast, v.declaration, v.asset, v.effective, v.source, v.generation); e != nil {
			return e
		}
		if kind == wavPackCorrectionKind {
			if e = recordWavPackCorrectionProof(ctx, tx, v.asset, correctionEnvelope); e != nil {
				return e
			}
		}
		// An accepted original survives a later source edit; only the still-current
		// declaration may be advanced. Do not revive stale validators or authority.
		// A replaced file counts as new, even when the publisher returned to
		// an older one.
		now := time.Now()
		result, e := tx.ExecContext(ctx, `UPDATE companion_declarations SET current_id=?1,next_at=CASE WHEN current_id=?1 THEN ?8 ELSE ?2 END,retry_at=0,failed_at=NULL,failures=0,failure_state='none',etag=?3,last_modified=?4 WHERE declaration_id=?5 AND source_generation=?6 AND generation=?7 AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=companion_declarations.podcast_id AND p.source_generation=?6)`, v.asset, catalogueDeadline(now.Add(companionRefreshDelay(kind, 0))), v.validators.ETag, v.validators.LastModified, v.declaration, v.source, v.generation, catalogueDeadline(now.Add(companionRefreshDelay(kind, published.keptFor(now)))))
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if len(refs) > 0 {
			batch := newCompanionBatch()
			batch.hint = v.hash
			if oversize {
				if e = restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
					return e
				}
				if e = markCompanionLimit(ctx, tx, podcast); e != nil {
					return e
				}
			}
			for _, ref := range refs {
				if e = rememberChapterLink(ctx, tx, batch, podcast, v.effective, ref.URL); e != nil {
					return e
				}
				// A stale journal is not fresh acquisition authority. Its
				// original and private evidence remain preserved; a current
				// declaration will be fetched before advancing children.
				if ref.Image != "" {
					loc := companionURL(v.effective, ref.Image)
					if loc != "" {
						batch.locators[loc] = true
					}
					if n == 1 {
						if e = recordCompanion(ctx, tx, batch, podcast, episode, v.source, v.generation, v.effective, companionDeclaration{Kind: "chapter-art", URL: ref.Image}, v.asset, nil); e != nil {
							return e
						}
					} else {
						if e = markCompanionLimit(ctx, tx, podcast); e != nil {
							return e
						}
					}
				}
			}
			if e = batch.retain(ctx, tx, podcast); e != nil {
				return e
			}
		}
		if n == 1 {
			if _, e = tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=? AND state='pending'`, v.declaration); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE companion_assets SET generation=max(generation,?) WHERE asset_id=?`, v.generation, v.asset); e != nil {
				return e
			}
		}
		if owned {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_intents SET phase='duplicate_cleanup' WHERE podcast_id=?`, podcast))
		}
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_file_intents WHERE podcast_id=? AND phase='prepared'`, podcast))
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-committed"); e != nil {
		return e
	}
	if owned {
		v.phase = "duplicate_cleanup"
		return cancel()
	}
	return nil
}

func recoverCompanionFiles(ctx context.Context, r *archiveRoots) error {

	cursor := ""
	for {
		var id string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT podcast_id FROM companion_file_intents WHERE restored=0 AND podcast_id>? ORDER BY podcast_id LIMIT 1`, cursor).Scan(&id)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		cursor = id
		if e = finishCompanionFile(ctx, r, id, nil); e != nil {
			if r.catalogue.recoveryRequired() || ctx.Err() != nil {
				return e
			}
			slog.Warn("an interrupted download of an extra could not be cleaned up yet", "reason", failureReason(e), "podcast", publicID(id))
		}
	}
}

func (s *archiveScheduler) retryCompanionFileIntent(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.recoveryRequired() {
		return
	}
	// Whatever a download waits for, removals of other files go on.
	_ = recoverRecordingRemovals(ctx, r)
	var id string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM companion_file_intents WHERE restored=0 ORDER BY podcast_id<=?,podcast_id LIMIT 1`, s.companionRecoveryCursor).Scan(&id)
	})
	if e != nil {
		return
	}
	s.companionRecoveryCursor = id
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return
	}
	defer unlock()
	if e = finishCompanionFile(ctx, r, id, nil); e != nil {
		slog.Warn("an interrupted download of an extra could not be checked again", "reason", failureReason(e), "podcast", publicID(id))
	}
}

// Read file claims in bounded keyset pages. Used by backup/restore to match
// the durable archive inventory to the exact catalogue baselines.
type companionFileClaim struct {
	podcast, id, hash string
	size              int64
	held              bool // the whole podcast is held; nothing can be said about its files
}

func companionClaim(ctx context.Context, c *catalogue, podcast, id string) (companionFileClaim, error) {
	v := companionFileClaim{podcast: podcast, id: id}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.sha256,f.size,p.held_reason IS NOT NULL FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.podcast_id=? AND a.asset_id=? AND a.state='retained'`, podcast, id).Scan(&v.hash, &v.size, &v.held)
	})
	return v, e
}

func verifyCompanionFileWithSchedule(ctx context.Context, r *archiveRoots, v companionFileClaim, remaining int64, cursor *verificationScheduleCursor) (string, int64, error) {
	if v.held {
		var e error
		if cursor != nil {
			cursor.held = true
			e = r.catalogue.write(ctx, func(tx *sql.Tx) error { return advanceScheduledVerificationCursor(ctx, tx, *cursor) })
		}
		return "held", 0, e
	}
	if v.size > remaining {
		return "", 0, errVerificationDeferred
	}
	status := "unreadable"
	var observed string
	var consumed int64
	d, e := protectedDirectory(ctx, r, v.podcast, false)
	if errors.Is(e, unix.ENOENT) {
		status = "missing"
	} else if e == nil {
		defer d.Close()
		f, e := inspectIntentFile(d, companionFilename(v.id))
		if e == nil && f == nil {
			status = "missing"
		} else if e == nil {
			defer f.close()
			if f.links == 1 && privateRegular(f.file) && f.size >= 0 && f.size <= maxRetainedCompanionBytes {
				if f.size > remaining {
					return "", 0, errVerificationDeferred
				}
				consumed = f.size
				observed, e = digestIntentFileBounded(ctx, f, maxRetainedCompanionBytes)
				if e == nil {
					status = "mismatch"
					if f.size == v.size && observed == v.hash {
						status = "verified"
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		return "", consumed, ctx.Err()
	}
	if cursor != nil {
		cursor.observed(consumed)
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_file_observations(asset_id,observed_sha256,status,checked_at) SELECT f.asset_id,?,?,? FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE f.asset_id=? AND f.size=? AND a.sha256=? AND a.podcast_id=? ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, dbText(observed), status, time.Now().UnixMilli(), v.id, v.size, v.hash, v.podcast)); err != nil {
			return err
		}
		if cursor != nil {
			return advanceScheduledVerificationCursor(ctx, tx, *cursor)
		}
		return nil
	})
	if e == nil && status == "unreadable" {
		r.results.unreadExtra(r.catalogue, v.podcast, v.id)
	}
	return status, consumed, e
}

// Inventory already hashes every ordinary file, including protected media.
// Compare the authoritative baselines rather than simply copying whatever
// bytes happen to occupy the names. A deletion in progress explicitly records
// which files have already been removed, so it remains backup-portable.
func verifyCompanionInventory(ctx context.Context, c *catalogue, inv treeInventory) error {
	return c.read(ctx, func(q *sql.Conn) error {
		p, e := readArchivePermissions(ctx, q)
		if e != nil {
			return e
		}
		return verifyCompanionInventoryQuery(ctx, q, inv, p)
	})
}

func verifyCompanionInventoryQuery(ctx context.Context, q catalogueQuery, inv treeInventory, p archivePermissions) error {
	rows, e := q.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id,a.sha256,f.size,coalesce(d.phase,x.phase,'') FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id LEFT JOIN deletion_files d ON d.podcast_id=a.podcast_id AND d.exact_name='companion-'||a.asset_id||'.asset' LEFT JOIN companion_removals x ON x.asset_id=a.asset_id ORDER BY a.asset_id`)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var v companionFileClaim
		var phase string
		if e = rows.Scan(&v.podcast, &v.id, &v.hash, &v.size, &phase); e != nil {
			return e
		}
		path := archivePrivate + "/" + protectedFolder(v.podcast) + "/" + companionFilename(v.id)
		entry, exists, e := inv.entry(ctx, path)
		if e != nil {
			return e
		}
		if phase == "removed" || phase == "unlinking" && !exists {
			if exists {
				return errCatalogue
			}
			continue
		}
		if !exists || entry.Kind != "file" || entry.Size != v.size || entry.SHA256 != v.hash || entry.Mode != privateFileMode || entry.UID != p.uid || entry.GID != p.gid || entry.Links != 1 {
			// A verified in-flight exact repair may still have the original
			// damaged inode (or an absent final name). Preserve this state
			// losslessly in backup; never change the expected baseline.
			if !verifyCompanionRepairBackup(ctx, q, inv, v, p) {
				return errCatalogue
			}
		}
	}
	return rows.Err()
}
