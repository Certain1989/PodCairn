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
		if c.version >= 11 {
			if e := q.QueryRowContext(ctx, `SELECT coalesce((SELECT mime FROM companion_intent_mimes WHERE podcast_id=?),'')`, podcast).Scan(&v.representation); e != nil {
				return e
			}
		}
		return q.QueryRowContext(ctx, `SELECT declaration_id,stage,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),dir_mount,dir_device,dir_inode,source_generation,generation,effective,coalesce(asset_id,''),coalesce(sha256,''),coalesce(size,0),phase,restored,etag,last_modified FROM companion_file_intents WHERE podcast_id=?`, podcast).Scan(&v.declaration, &v.stage, &v.stageID.mount, &v.stageID.device, &v.stageID.inode, &v.dirID.mount, &v.dirID.device, &v.dirID.inode, &v.source, &v.generation, &v.effective, &v.asset, &v.hash, &v.size, &v.phase, &v.restored, &v.validators.ETag, &v.validators.LastModified)
	})
	return v, e
}

// Qualification of an original is separate from consumer presentation. This
// path accepts qualified encoded transcript material and bounded raster
// images and chapter JSON, not arbitrary opaque payloads.
func qualifyLargeCompanion(ctx context.Context, f *intentFile, kind, mime string) error {
	switch kind {
	case wavPackCorrectionKind:
		_, e := wavPackEnvelope(ctx, f.file, f.size, true)
		return e
	case "transcript":
		return validateLargeTranscript(ctx, f, mime)
	case "chapters":
		_, _, e := largeChapterReferences(ctx, f)
		return e
	case "artwork", "chapter-art":
		_, e := largeArtwork(ctx, f, false)
		return e
	default:
		return errMediaHeld
	}
}

// Decode a bounded original using the same serialized raster decoder and
// derivative output limit as ordinary artwork. Raw originals are never served.
func largeArtwork(ctx context.Context, f *intentFile, render bool) ([]byte, error) {
	if !coverDecode.TryLock() {
		return nil, errBudget
	}
	defer coverDecode.Unlock()
	var header [12]byte
	if f.size >= int64(len(header)) {
		if _, e := f.file.ReadAt(header[:], 0); e != nil {
			return nil, e
		}
		if string(header[:4]) == "RIFF" && string(header[8:]) == "WEBP" {
			if render {
				return nil, errCover
			}
			return nil, inspectWebPStillReader(ctx, f.file, f.size)
		}
	}
	reader := func() io.Reader { return backupContextReader{ctx, io.NewSectionReader(f.file, 0, f.size)} }
	cfg, kind, e := image.DecodeConfig(reader())
	if e != nil || (kind != "jpeg" && kind != "png") || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return nil, errCover
	}
	suffix := []byte{0xff, 0xd9}
	if kind == "png" {
		suffix = []byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}
	}
	end := make([]byte, len(suffix))
	if f.size < int64(len(end)) {
		return nil, errCover
	}
	if _, e = f.file.ReadAt(end, f.size-int64(len(end))); e != nil || !bytes.Equal(end, suffix) {
		return nil, errCover
	}
	im, actual, e := image.Decode(reader())
	if e != nil || actual != kind || im.Bounds().Dx() != cfg.Width || im.Bounds().Dy() != cfg.Height {
		return nil, errCover
	}
	if !render {
		return nil, ctx.Err()
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxCoverBytes}
	if jpeg.Encode(w, im, &jpeg.Options{Quality: 85}) != nil {
		return nil, errCover
	}
	return buf.Bytes(), ctx.Err()
}

// Caller holds the podcast lock. Reserve an intent before creating scratch;
// an uncertain commit or a crash cannot authorize adopting unknown bytes.
func retainLargeCompanion(ctx context.Context, r *archiveRoots, a companionAsset, p feedControl, effective string, body io.Reader, length int64, closeBody func() error, validators FeedValidators, fault acquisitionFault) error {
	if a.kind != "transcript" && a.kind != "artwork" && a.kind != "chapter-art" && a.kind != "chapters" && a.kind != wavPackCorrectionKind {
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
			_, e = tx.ExecContext(ctx, `INSERT INTO companion_intent_mimes VALUES(?,?)`, a.podcast, a.representation)
		}
		return e
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-intent"); e != nil {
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
	valid := se == nil && fe == nil && os.SameFile(st, fs) && f.links == 1 && f.mode == 0600
	f.close()
	if !valid {
		return errAcquisitionHeld
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_intents SET stage_mount=?,stage_device=?,stage_inode=? WHERE podcast_id=? AND phase='receiving' AND stage_inode IS NULL`, identity.mount, identity.device, identity.inode, a.podcast))
	})
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "companion-identified"); e != nil {
		return e
	}
	h := sha256.New()
	n, we := io.CopyBuffer(io.MultiWriter(stage, h), io.LimitReader(backupContextReader{ctx, body}, maxLargeCompanionBytes+1), make([]byte, 64<<10))
	if closeBody != nil {
		we = errors.Join(we, closeBody())
	}
	if we != nil || n <= maxCompanionBytes || n > maxLargeCompanionBytes || length >= 0 && n != length {
		stage.Close()
		return errBodyRead
	}
	if stage.Chmod(0640) != nil || stage.Sync() != nil || stage.Close() != nil || r.staging.Sync() != nil {
		return errAcquisitionHeld
	}
	hash := fmt.Sprintf("%x", h.Sum(nil))
	f, e = inspectIntentFile(r.staging, stageName)
	if e != nil || !f.matches(identity) || f.links != 1 || f.mode != 0640 || f.size != n {
		f.close()
		return errAcquisitionHeld
	}
	defer f.close()
	if e = qualifyLargeCompanion(ctx, f, a.kind, a.representationMIME()); e != nil {
		return e
	}
	if actual, e := digestIntentFileBounded(ctx, f, maxLargeCompanionBytes); e != nil || actual != hash {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "companion-staged"); e != nil {
		return e
	}
	id := companionVersionID(a, hash, effective)
	// Prefer an existing, owned exact representation. A damaged candidate is
	// never replaced, and its original baseline stays immutable.
	var existing string
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.podcast_id=? AND a.episode_id IS ? AND a.kind=? AND a.mime=? AND a.language=? AND a.parent_id IS ? AND a.sha256=? AND f.size=? AND (a.kind!='chapters' OR a.effective=?)`+companionRepresentationMatch(r.catalogue.version, "a")+` ORDER BY a.asset_id LIMIT 1`, a.podcast, dbText(a.episode), a.kind, a.mime, a.language, dbText(a.parent), hash, n, effective, a.representation).Scan(&existing)
	})
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if existing != "" {
		id = existing
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		now, e := loadFeedControl(ctx, tx, a.podcast)
		if e != nil {
			return e
		}
		if !now.current(feedScope{requested: p.locator, source: p.source, generation: p.generation}) || now.hash != p.hash {
			return errAcquisitionHeld
		}
		if e = retainPrivateLocators(ctx, tx, a.podcast, map[string]bool{effective: true}); e != nil {
			return e
		}
		if effective != a.locator {
			validators = FeedValidators{}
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
	if f == nil || f.links != 1 || f.mode != 0640 || f.size != size {
		return false
	}
	h, e := digestIntentFileBounded(ctx, f, maxLargeCompanionBytes)
	return e == nil && h == hash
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
			if !stage.matches(v.stageID) || stage.links != 1 || (stage.mode != 0600 && stage.mode != 0640) || stage.size > maxLargeCompanionBytes+1 {
				return errAcquisitionHeld
			}
			if v.phase == "duplicate_cleanup" && !exactCompanionFile(ctx, stage, v.size, v.hash) {
				return errAcquisitionHeld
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
			return errAcquisitionHeld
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
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? AND a.asset_id=? AND f.size=? AND a.sha256=?`+companionRepresentationMatch(r.catalogue.version, "a")+`)`, podcast, v.asset, v.size, v.hash, v.representation).Scan(&owned)
	})
	if e != nil {
		return e
	}
	if owned {
		if !exactCompanionFile(ctx, final, v.size, v.hash) || !stage.matches(v.stageID) || !exactCompanionFile(ctx, stage, v.size, v.hash) {
			return errAcquisitionHeld
		}
	} else if final == nil {
		if !stage.matches(v.stageID) || !exactCompanionFile(ctx, stage, v.size, v.hash) {
			return errAcquisitionHeld
		}
		if e = unix.Renameat2(int(r.staging.Fd()), v.stage, int(target.Fd()), name, unix.RENAME_NOREPLACE); e != nil {
			return e
		}
	} else if stage != nil || !final.matches(v.stageID) || !exactCompanionFile(ctx, final, v.size, v.hash) {
		return errAcquisitionHeld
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
		return errAcquisitionHeld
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
		refs, oversize, e = largeChapterReferences(ctx, published)
		if e != nil || !exactCompanionFile(ctx, published, v.size, v.hash) {
			return errAcquisitionHeld
		}
	}
	var correctionEnvelope string
	if kind == wavPackCorrectionKind {
		correctionEnvelope, e = wavPackEnvelope(ctx, published.file, published.size, true)
		if e != nil || !exactCompanionFile(ctx, published, v.size, v.hash) {
			return errAcquisitionHeld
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
			if _, e := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256,effective) SELECT ?,podcast_id,episode_id,kind,locator,mime,language,parent_id,?,?,'retained',x'',?,? FROM companion_declarations WHERE declaration_id=?`, v.asset, v.source, v.generation, v.hash, v.effective, v.declaration); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `INSERT INTO companion_files VALUES(?,?)`, v.asset, v.size); e != nil {
				return e
			}
			if v.representation != "" {
				if _, e := tx.ExecContext(ctx, `INSERT INTO companion_representation_mimes VALUES(?,?)`, v.asset, v.representation); e != nil {
					return e
				}
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO companion_versions VALUES(?,?,?,?,?,?) ON CONFLICT(declaration_id,asset_id,source_generation,effective) DO UPDATE SET last_generation=max(last_generation,excluded.last_generation)`, v.declaration, v.asset, v.source, v.effective, v.generation, v.generation); e != nil {
			return e
		}
		if kind == wavPackCorrectionKind {
			if e = recordWavPackCorrectionProof(ctx, tx, v.asset, correctionEnvelope); e != nil {
				return e
			}
		}
		// An accepted original survives a later source edit; only the still-current
		// declaration may be advanced. Do not revive stale validators or authority.
		result, e := tx.ExecContext(ctx, `UPDATE companion_declarations SET current_id=?,next_at=?,retry_at=0,etag=?,last_modified=? WHERE declaration_id=? AND source_generation=? AND generation=? AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=companion_declarations.podcast_id AND p.source_generation=?)`, v.asset, time.Now().Add(companionRefreshInterval).Unix(), v.validators.ETag, v.validators.LastModified, v.declaration, v.source, v.generation, v.source)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if len(refs) > 0 {
			batch := newCompanionBatch(r.catalogue.version)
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
			if e = retainPrivateLocators(ctx, tx, podcast, batch.locators); e != nil {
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
	if r.catalogue.version < 8 {
		return nil
	}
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
			slog.Warn("companion file reconciliation incomplete", "reason", failureReason(e), "podcast", publicID(id))
		}
	}
}

func (s *legacyScheduler) retryCompanionFileIntent(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.version < 8 || r.catalogue.recoveryRequired() {
		return
	}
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
		slog.Warn("companion file recheck incomplete", "reason", failureReason(e), "podcast", publicID(id))
	}
}

// Read file claims in bounded keyset pages. Used by backup/restore to match
// the durable archive inventory to the exact catalogue baselines.
type companionFileClaim struct {
	podcast, id, hash string
	size              int64
}

func companionClaim(ctx context.Context, c *catalogue, podcast, id string) (companionFileClaim, error) {
	v := companionFileClaim{podcast: podcast, id: id}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.sha256,f.size FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? AND a.asset_id=? AND a.state='retained'`, podcast, id).Scan(&v.hash, &v.size)
	})
	return v, e
}
func verifyCompanionFile(ctx context.Context, r *archiveRoots, v companionFileClaim, remaining int64) (string, int64, error) {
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
			if f.links == 1 && f.mode == 0640 && f.size >= 0 && f.size <= maxLargeCompanionBytes {
				if f.size > remaining {
					return "", 0, errVerificationDeferred
				}
				consumed = f.size
				observed, e = digestIntentFileBounded(ctx, f, maxLargeCompanionBytes)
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
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_file_observations(asset_id,observed_sha256,status,checked_at) SELECT f.asset_id,?,?,? FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE f.asset_id=? AND f.size=? AND a.sha256=? AND a.podcast_id=? ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, dbText(observed), status, time.Now().UTC().Format(time.RFC3339Nano), v.id, v.size, v.hash, v.podcast))
	})
	return status, consumed, e
}

// Inventory already hashes every ordinary file, including protected media.
// Compare the authoritative baselines rather than simply copying whatever
// bytes happen to occupy the names. A deletion in progress explicitly records
// which files have already been removed, so it remains backup-portable.
func verifyCompanionInventory(ctx context.Context, c *catalogue, inv treeInventory) error {
	if c.version < 8 {
		return nil
	}
	paths := make(map[string]inventoryEntry, len(inv.Entries))
	for _, v := range inv.Entries {
		paths[v.Path] = v
	}
	return c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id,a.sha256,f.size,coalesce(d.phase,'') FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id LEFT JOIN deletion_files d ON d.podcast_id=a.podcast_id AND d.exact_name='companion-'||a.asset_id||'.asset' ORDER BY a.asset_id`)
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
			p := archivePrivate + "/" + protectedFolder(v.podcast) + "/" + companionFilename(v.id)
			entry, exists := paths[p]
			if phase == "removed" || phase == "unlinking" && !exists {
				if exists {
					return errCatalogue
				}
				continue
			}
			if !exists || entry.Kind != "file" || entry.Size != v.size || entry.SHA256 != v.hash || entry.Mode != 0640 || entry.Links != 1 {
				// A verified in-flight exact repair may still have the original
				// damaged inode (or an absent final name). Preserve this state
				// losslessly in backup; never change the expected baseline.
				if c.version < 9 || !verifyCompanionRepairBackup(ctx, q, inv, paths, v) {
					return errCatalogue
				}
			}
		}
		return rows.Err()
	})
}
