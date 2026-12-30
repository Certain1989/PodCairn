package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"time"
)

type catalogueJob struct {
	id, podcast, folder, publisher, reserved string
	source, generation                       int64
	ordinal                                  uint32
	meta                                     PodcastMeta
	ep                                       EpisodeEntry
	allowProtected                           bool
	transfer                                 transferProof
	alternate, selectedAlternate             string
	alternateLength                          int64
	receipt                                  *mediaReceipt
}

// Build a complete redaction context with bounded working memory. Never
// expose partial evidence or erase the effect of unknown history.
func classifyCatalogue(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta) error {
	allowed, e := catalogueMetadataPolicy(ctx, q, podcast, m)
	if e != nil || !allowed {
		return e
	}
	defer func() {
		if !m.metadataClassified {
			m.MetadataContextRestricted = true
		}
	}()

	return classifyNativeEvidence(ctx, q, podcast, m)

}

// Both the full classifier and the label-only projection use the same
// completeness, operator preference and durable restriction decisions.
// A false result means no descriptive output may be qualified.
func catalogueMetadataPolicy(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta) (bool, error) {
	classifyMetadata(m, nil)
	var unknown bool
	var strictMetadata bool
	if e := q.QueryRowContext(ctx, `SELECT p.metadata_history_unknown OR p.index_history_unknown OR (NOT ? AND `+mediaProtectionIncompleteSQL+`) OR EXISTS(SELECT 1 FROM episodes WHERE podcast_id=p.podcast_id AND locator_history_unknown=1),p.strict_metadata FROM podcasts p WHERE podcast_id=?`, m.managementView, podcast).Scan(&unknown, &strictMetadata); e != nil {
		return false, e
	}
	m.descriptiveMetadata = !strictMetadata
	var e error
	m.MetadataContextRestricted, e = contextRestricted(ctx, q, podcast)
	if e != nil {
		return false, e
	}
	if unknown {
		m.MetadataHistoryUnknown = true
	}
	if m.MetadataHistoryUnknown || m.MetadataContextRestricted {
		return false, nil
	}
	return true, nil
}

// The catalogue connection may already be inside a write transaction. Close
// each bounded page before looking up compact GUID roles on that connection.
func classifyNativeEvidence(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta) error {
	b := newMetadataBuilder(ctx, m.descriptiveMetadata)
	defer b.close()
	complete, e := visitNativeEvidence(ctx, q, podcast, m, func(raw string, kind locatorEvidence) bool {
		return collectMetadataLocator(m, raw, kind, b.secret, func(v string) bool { return b.add(v, true) })
	})
	if e != nil {
		return e
	}
	if !complete {
		return b.err
	}
	return b.finish(m)
}

// A false callback stops traversal without qualifying any partial context.
func visitNativeEvidence(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta, add func(string, locatorEvidence) bool) (bool, error) {
	if !add(m.FeedURL, evidenceFeed) || !add(m.ImageURL, evidenceLocator) {
		return false, ctx.Err()
	}
	var compact bool
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, podcast).Scan(&compact); e != nil {
		return false, e
	}
	const pageSize = 256
	after := ""
	for {
		page, e := nativeEvidencePage(ctx, q, podcast, after, compact, pageSize)
		if e != nil {
			return false, e
		}
		for _, v := range page {
			if !add(v.value, v.kind) {
				return false, ctx.Err()
			}
			after = v.value
		}
		if len(page) < pageSize {
			break
		}
	}
	return ctx.Err() == nil, ctx.Err()
}

type nativeLocatorEvidence struct {
	value string
	kind  locatorEvidence
}

// A closed cursor is essential: compact identities are looked up on the same
// single connection. Export snapshots use a smaller page and release admission
// between chunks, but classify exactly the same evidence as other consumers.
func nativeEvidencePage(ctx context.Context, q catalogueQuery, podcast, after string, compact bool, limit int) ([]nativeLocatorEvidence, error) {
	rows, e := q.QueryContext(ctx, `SELECT l.value, l.role, EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=l.podcast_id AND e.guid=l.value) OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=l.podcast_id AND o.identity_guid=l.value) OR EXISTS(SELECT 1 FROM publisher_identity_links i WHERE i.podcast_id=l.podcast_id AND i.kind='guid' AND i.value=l.value) OR EXISTS(SELECT 1 FROM publisher_deferrals d WHERE d.podcast_id=l.podcast_id AND d.kind='guid' AND d.value=l.value) FROM private_locators l WHERE l.podcast_id=? AND l.value>? ORDER BY l.value LIMIT ?`, podcast, after, limit)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	page := make([]nativeLocatorEvidence, 0, limit)
	for rows.Next() {
		var v nativeLocatorEvidence
		var role string
		var guid bool
		if e = rows.Scan(&v.value, &role, &guid); e != nil {
			return nil, e
		}
		// The feed's own address keeps the strictest reading of its parts,
		// then an identity role is the strongest, then any locator.
		switch {
		case role == locatorRoleFeed:
			v.kind = evidenceFeed
		case guid:
			v.kind = evidenceGUID
		case role == locatorRoleLink:
			v.kind = evidenceLink
		}
		page = append(page, v)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if e = rows.Close(); e != nil {
		return nil, e
	}
	if compact {
		for i := range page {
			v := &page[i]
			if v.kind != evidenceGUID && v.kind != evidenceFeed {
				var guid bool
				if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?)`, podcast, compactIdentity(v.value, "", false)).Scan(&guid); e != nil {
					return nil, e
				}
				if guid {
					v.kind = evidenceGUID
				}
			}
		}
	}
	return page, nil
}

func nextCatalogueJob(ctx context.Context, c *catalogue, podcast string) (catalogueJob, error) {
	return nextCatalogueJobAfter(ctx, c, podcast, 0)
}

func nextCatalogueJobAfter(ctx context.Context, c *catalogue, podcast string, after uint32) (catalogueJob, error) {
	return selectCatalogueJob(ctx, c, podcast, after, true)
}

// A scheduling probe applies exactly the same identity and current-snapshot
// eligibility predicate, but does not build a private presentation snapshot
// that would immediately be discarded. Actual acquisition always qualifies.
func catalogueJobAvailable(ctx context.Context, c *catalogue, podcast string) error {
	_, e := selectCatalogueJob(ctx, c, podcast, 0, false)
	return e
}

// goneForNow reports whether the publisher's server just said that it doesn't
// have the recording of an episode, and that this is recorded.
func goneForNow(ctx context.Context, c *catalogue, podcast, episode string, cause error) (gone bool) {
	var failure *mediaHTTPFailure
	if !errors.As(cause, &failure) || answerCause(failure.status) != causeGone {
		return false
	}
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=?1 AND e.episode_id=?2 AND `+goneEpisodeSQL("?3")+`)`, podcast, episode, time.Now().UnixMilli()).Scan(&gone)
	})
	return e == nil && gone
}

// recordingMissing reports whether an episode of the podcast is left out for now
// because the publisher's server doesn't have its recording.
func recordingMissing(ctx context.Context, c *catalogue, podcast string) (missing bool, e error) {
	e = c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=?1 AND e.phase='pending' AND `+goneEpisodeSQL("?2")+`)`, podcast, time.Now().UnixMilli()).Scan(&missing)
	})
	return missing, e
}

func selectCatalogueJob(ctx context.Context, c *catalogue, podcast string, after uint32, qualify bool) (catalogueJob, error) {
	var j catalogueJob
	j.allowProtected = true
	e := c.read(ctx, func(conn *sql.Conn) error {
		var pub publicationDate
		limit, day, now := accessLimits(time.Now())
		if e := conn.QueryRowContext(ctx, `SELECT e.episode_id,e.podcast_id,p.folder_name,p.publisher,p.source_generation,p.generation,e.ordinal,p.source_url,p.title,p.author,p.image_url,e.title,e.published,e.published_subms,e.current_locator,coalesce(e.advisory_length,0),coalesce(pc.exact_name,''),e.identity_kind,coalesce(e.guid,'') FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims pc ON pc.episode_id=e.episode_id WHERE e.podcast_id=?1 AND e.phase='pending' AND `+locatorEligibilitySQL("e", "p")+` AND e.error_code IS NULL AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict') AND e.ordinal IS NOT NULL AND e.current_locator IS NOT NULL AND e.locator_source_generation=p.source_generation AND p.accepted_generation=p.generation AND p.accepted_source_generation=p.source_generation AND p.paused=0 AND p.held_reason IS NULL AND NOT `+mediaProtectionIncompleteSQL+` AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND e.ordinal>?2 AND NOT `+refusedTodaySQL("?1", problemEpisode, "e.episode_id", "?3", "?4", "?5")+` AND NOT `+goneEpisodeSQL("?5")+` ORDER BY e.ordinal LIMIT 1`, podcast, after, limit, day, now).Scan(&j.id, &j.podcast, &j.folder, &j.publisher, &j.source, &j.generation, &j.ordinal, &j.meta.FeedURL, &j.meta.Title, &j.meta.Author, &j.meta.ImageURL, &j.ep.Title, &pub.ms, &pub.subms, &j.ep.EnclosureURL, &j.ep.EnclosureLength, &j.reserved, &j.ep.IdentityKind, &j.ep.GUID); e != nil {
			return e
		}
		if !qualify {
			return nil
		}
		j.meta.SourceGeneration = uint64(j.source)
		j.ep.PubDate = pub.Time()

		if e := loadAudioAlternate(ctx, conn, &j); e != nil {
			return e
		}

		return c.classify(ctx, conn, podcast, &j.meta)
	})
	return j, e
}

func qualifiedCatalogueFilename(ctx context.Context, r *archiveRoots, j catalogueJob, q qualifiedMedia) (string, error) {
	if !validQualifiedMedia(q.format, "episode"+q.extension) {
		return "", errMediaHeld
	}
	if j.reserved != "" {
		return j.reserved, nil
	}
	date := "undated"
	if !j.ep.PubDate.IsZero() {
		date = j.ep.PubDate.UTC().Format("2006-01-02")
	}
	base := date + "-" + publicFileName(&j.meta, &j.ep)
	// Snapshot occupied stems once, including unowned filesystem entries and
	// retained claims for absent files. A large undated or same-title backlog
	// must not exhaust an arbitrary small collision-suffix limit.
	dir, e := r.openMediaDirectory(j.folder)
	if e != nil {
		return "", e
	}
	defer dir.Close()
	snap, e := snapshotDirectory(ctx, dir)
	if e != nil {
		return "", e
	}
	defer snap.close()
	// Include reserved-but-absent names in the same disk-backed collision index.
	if _, e = snap.db.ExecContext(ctx, `CREATE TABLE claims(stem TEXT PRIMARY KEY) WITHOUT ROWID`); e != nil {
		return "", e
	}
	e = r.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, e := c.QueryContext(ctx, `SELECT claim_key,stem_key FROM path_claims WHERE podcast_id=? UNION ALL SELECT claim_key,stem_key FROM path_aliases WHERE podcast_id=?`, j.podcast, j.podcast)
		if e != nil {
			return e
		}
		defer rows.Close()
		tx, e := snap.db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		for rows.Next() {
			var key, stem string
			if e = rows.Scan(&key, &stem); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO claims VALUES(?),(?)`, claimStem(key), stem); e != nil {
				return e
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		return tx.Commit()
	})
	if e != nil {
		return "", e
	}
	// A private original also needs a name that is free in its own folder. One
	// that a restored catalogue doesn't know can be there.
	var private *directoryIndex
	if q.protected {
		d, e := protectedDirectory(ctx, r, j.podcast, true)
		if e != nil {
			return "", e
		}
		defer d.Close()
		if private, e = snapshotDirectory(ctx, d); e != nil {
			return "", e
		}
		defer private.close()
	}
	for i := int64(1); ; i++ {
		if e = ctx.Err(); e != nil {
			return "", e
		}
		name := base + q.extension
		if i > 1 {
			name = fmt.Sprintf("%s-%d%s", base, i, q.extension)
		}
		if len(name) > 180 || i == math.MaxInt64 {
			return "", errOccupied
		}
		stem := claimStem(name)
		var occupied bool
		e = snap.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM names WHERE stem=?) OR EXISTS(SELECT 1 FROM claims WHERE stem=?)`, stem, stem).Scan(&occupied)
		if e != nil {
			return "", e
		}
		if !occupied && private != nil {
			if e = private.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM names WHERE stem=? OR comparison=?)`, stem, foldName(name)).Scan(&occupied); e != nil {
				return "", e
			}
		}
		if !occupied {
			if !snap.stable(dir) {
				return "", errInspectionUncertain
			}
			return name, nil
		}
	}

}

// Actual checked stream, raw hash, exclusively owned scratch and final tag
// readback. Only a fully prepared final inode enters the publication protocol.
// Caller holds the podcast's writer exclusion and a worst-case disk budget.
func ingestCatalogueEpisode(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob) error {
	return withOwnMetadata(ctx, func(ctx context.Context) error {
		return ingestCatalogueEpisodeWithFault(ctx, r, client, j, nil)
	})
}
func ingestCatalogueEpisodeWithFault(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, fault acquisitionFault) error {
	// Fault-boundary tests exercise a single transaction. Production fallback
	// starts a second transaction only after the first was durably abandoned.
	if fault != nil || j.alternate == "" || j.alternate == j.ep.EnclosureURL || j.reserved != "" {
		return ingestCatalogueEpisodeOnce(ctx, r, client, j, fault, true)
	}
	e := ingestCatalogueEpisodeOnce(ctx, r, client, j, nil, false)
	if e == nil || ctx.Err() != nil || r.catalogue.recoveryRequired() || !alternateEligibleError(e) {
		return e
	}
	var eligible bool
	check := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN audio_alternates a ON a.episode_id=e.episode_id WHERE e.episode_id=? AND e.phase='pending' AND e.error_code IS NULL AND e.current_locator=? AND p.source_generation=? AND p.generation=? AND p.accepted_source_generation=p.source_generation AND p.accepted_generation=p.generation AND a.source_generation=p.source_generation AND a.generation=p.generation AND a.locator=? AND a.advisory_length=? AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM path_claims n WHERE n.episode_id=e.episode_id))`, j.id, j.ep.EnclosureURL, j.source, j.generation, j.alternate, j.alternateLength).Scan(&eligible)
	})
	if check != nil {
		return check
	}
	if !eligible || !additionalMediaAttempt(client) {
		return e
	}
	j.ep.EnclosureURL, j.ep.EnclosureLength = j.alternate, j.alternateLength
	j.selectedAlternate = j.alternate
	return ingestCatalogueEpisodeOnce(ctx, r, client, j, nil, true)
}
func ingestCatalogueEpisodeOnce(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, fault acquisitionFault, holdMediaFailure bool) (result error) {
	id, e := beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	if e != nil {
		return e
	}
	// The named result allows the final recovery check to retain the original
	// error and add uncertainty, rather than report ordinary failure.
	// Every failed acquisition must leave a durably resolved or held intent.
	// If contention, cancellation or another error prevents proving that state,
	// stop the writer and let startup reconcile under the exclusive root locks.
	defer func() {
		if result == nil {
			return
		}
		if fault == nil && markOperationalJournal(ctx, r, id) {
			return
		}
		v, check := loadAcquisitionIntent(recording(ctx), r.catalogue, id)
		if errors.Is(check, sql.ErrNoRows) || check == nil && v.hold != "" {
			return
		}
		r.catalogue.requireRecovery()
		result = errors.Join(result, errCatalogueUncertain)
	}()
	ctx, _ = withAudioScan(ctx, "")
	ctx = r.withPictureResults(ctx, j.podcast)
	err := streamCatalogueEpisodeWithFault(ctx, r, client, j, id, fault)
	if err == nil {
		return nil
	}
	// Preserve uncertain commits/namespace operations; recovery must reopen.
	if errors.Is(err, errCatalogueUncertain) {
		return err
	}
	if ctx.Err() != nil {
		// A stopped download owns only its private partial file. Discard it
		// now; anything unproven keeps its journal entry for reconciliation.
		clean := recording(ctx)
		if v, e := loadAcquisitionIntent(clean, r.catalogue, id); fault == nil && e == nil && v.phase == "acquiring" && v.hold == "" {
			if e = finishAcquisition(clean, r, id, nil); errors.Is(e, errCatalogueUncertain) {
				return e
			}
		}
		return err
	}
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.phase != "acquiring" || v.hold != "" {
		return err
	}
	if e = finishAcquisition(ctx, r, id, nil); e != nil {
		return e
	}
	if notificationActualFailure(err) {
		if e = recordEpisodeNotificationFailure(ctx, r.catalogue, j, err, time.Now()); e != nil {
			return errors.Join(err, e)
		}
	}
	// An occupied path must always be held; media rejection is held only
	// when this acquisition attempt is authorized to do so.
	if (holdMediaFailure && errors.Is(err, errMediaHeld)) || errors.Is(err, errOccupied) {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='held',error_code=? WHERE episode_id=? AND phase='pending'`, failureReason(err), j.id)); e != nil {
				return e
			}
			return recordAssessment(ctx, tx, j.id)
		}); e != nil {
			return e
		}
	}
	return err
}
func streamCatalogueEpisodeWithFault(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, id string, fault acquisitionFault) error {
	raw, n, rawHash, declared, e := receiveCatalogueRawLimit(ctx, r, client, &j, id, fault, clientResourceBudgets(client).episodeBytes())
	if e != nil {
		return e
	}
	defer raw.Close()
	stage, e := createAcquisitionStageWithFault(ctx, r, id, fault)
	if e != nil {
		return e
	}
	defer stage.Close()
	// Inspection and decoding also work only on the staged copy.
	reclaim := lendPodcast(j.podcast)
	defer reclaim()
	qualified, e := qualifyCatalogueMedia(ctx, stage, raw, n, declared, j, fault)
	if e != nil {
		return e
	}
	qualified, e = qualifyDecodedCandidate(ctx, r.staging, id+".mp3", stage, qualified, j.allowProtected)
	reclaim()
	if e != nil {
		return e
	}
	if e = tripAcquisition(fault, "after-tag-readback"); e != nil {
		return e
	}
	if stage.Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-tag-file-sync"); e != nil {
		return e
	}
	if stage.Close() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-tag-close"); e != nil {
		return e
	}
	if raw.Close() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-raw-close"); e != nil {
		return e
	}
	if e = clearAcquisitionRawWithFault(ctx, r, id, fault); e != nil {
		return e
	}
	name, e := qualifiedCatalogueFilename(ctx, r, j, qualified)
	if e != nil {
		return e
	}
	qualified.selectedAlternate, qualified.receipt = j.selectedAlternate, j.receipt
	if e = prepareQualifiedAcquisition(ctx, r, id, name, rawHash, qualified, fault); e != nil {
		return e
	}
	return finishAcquisition(ctx, r, id, fault)
}

func reserveCatalogueJobWithLimit(ctx context.Context, r *archiveRoots, limit int64) (func(), error) {
	release, e := reserveArchiveDisk(ctx, r, r.media, 3*limit)
	if e != nil {
		return nil, e
	}
	configRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		release()
		return nil, recordArchiveDiskError(ctx, r, e)
	}
	return func() { configRelease(); release() }, nil
}

// Used only by explicit interruption tests; production passes a nil hook.
type firstWriteFault struct {
	w     io.Writer
	fault acquisitionFault
	hit   bool
}

func (w *firstWriteFault) Write(p []byte) (int, error) {
	if w.hit {
		return w.w.Write(p)
	}
	w.hit = true
	// Stop after a real partial write, even for tiny fixture media.
	n, e := w.w.Write(p[:min(len(p), 128)])
	if e != nil {
		return n, e
	}
	if e = tripAcquisition(w.fault, "during-raw-stream"); e != nil {
		return n, e
	}
	m, e := w.w.Write(p[n:])
	return n + m, e
}

// Effective media locators protect later display and tag classification, not
// acquisition authority. The intent carries a durable barrier before network
// I/O, so nothing is published or served from a context that may still grow.
const mediaProtectionArmed = "media-protection-armed"
const mediaProtectionHold = "media-protection-incomplete"
const mediaProtectionRetained = "media-protection-retained"
const mediaProtectionStatesSQL = `('` + mediaProtectionArmed + `','` + mediaProtectionHold + `','` + mediaProtectionRetained + `')`
const mediaProtectionIncompleteSQL = `(p.held_reason IS 'ancillary-fetch' OR EXISTS(SELECT 1 FROM intents mpi JOIN episodes mpe ON mpe.episode_id=mpi.episode_id WHERE mpe.podcast_id=p.podcast_id AND mpi.held_reason IN ` + mediaProtectionStatesSQL + `))`

func beginMediaProtection(ctx context.Context, c *catalogue, j *catalogueJob, id string, fault acquisitionFault) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason=? WHERE txn_id=? AND episode_id=? AND held_reason IS NULL AND raw_inode IS NULL AND stage_inode IS NULL AND (kind='acquire' AND phase='acquiring' OR kind='repair' AND phase='repair_preview' AND repair_source_kind='upstream') AND EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.episode_id=intents.episode_id AND p.podcast_id=? AND p.held_reason IS NULL AND p.source_generation=intents.source_generation AND p.generation=intents.generation AND NOT `+mediaProtectionIncompleteSQL+`)`, mediaProtectionArmed, id, j.id, j.podcast)); e != nil {
			return e
		}
		if e := locatorUsed(ctx, tx, j.podcast, j.ep.EnclosureURL); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-media-protection-begin-commit")
	})
}

func advanceMediaProtection(ctx context.Context, c *catalogue, j *catalogueJob, id, from string, to any, fault acquisitionFault, point string) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason=? WHERE txn_id=? AND episode_id=? AND held_reason=? AND raw_inode IS NULL AND stage_inode IS NULL AND EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.episode_id=intents.episode_id AND p.podcast_id=? AND p.held_reason IS NULL AND p.source_generation=intents.source_generation AND p.generation=intents.generation)`, to, id, j.id, from, j.podcast)); e != nil {
			return e
		}
		return tripAcquisition(fault, point)
	})
}

// Called before startup reconciliation, and during restore before any restored
// intent may be resolved. Every destination is retained before it is followed,
// so an interruption can only lose an address that was never requested. No
// stored byte came from it, and the next attempt records its own destinations.
func sealInterruptedMediaProtection(ctx context.Context, tx *sql.Tx, restored bool) error {
	if _, e := tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=NULL WHERE held_reason='ancillary-fetch'`); e != nil {
		return e
	}
	var reason any
	if restored {
		reason = "restored-identity-unverified"
	}
	_, e := tx.ExecContext(ctx, `UPDATE intents SET held_reason=? WHERE held_reason IN `+mediaProtectionStatesSQL, reason)
	return e
}

// Earlier versions restricted the podcast for good after an interruption. What
// the restriction kept from qualifying is examined again without it.
func liftInterruptedRestrictions(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM delivery_copies WHERE episode_id IN (SELECT e.episode_id FROM media_context_restrictions r JOIN episodes e ON e.podcast_id=r.podcast_id JOIN protected_originals pr ON pr.episode_id=e.episode_id WHERE r.reason='interrupted-context' AND pr.reason IN ('unqualified-media-metadata','unqualified-embedded-artwork','unqualified-media-disclosure')); DELETE FROM media_context_restrictions WHERE reason='interrupted-context'`)
	return e
}

func recoverMediaProtection(ctx context.Context, c *catalogue) error {
	var pending bool
	if e := c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents WHERE held_reason IN `+mediaProtectionStatesSQL+`) OR EXISTS(SELECT 1 FROM podcasts WHERE held_reason='ancillary-fetch') OR EXISTS(SELECT 1 FROM media_context_restrictions WHERE reason='interrupted-context')`).Scan(&pending)
	}); e != nil || !pending {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		return errors.Join(sealInterruptedMediaProtection(ctx, tx, false), liftInterruptedRestrictions(ctx, tx))
	})
}

func completeMediaProtection(ctx context.Context, c *catalogue, j *catalogueJob, id string, fault acquisitionFault) error {
	// Network cancellation is not evidence that the committed history is lost.
	// Commit the positive proof separately so failure/uncertainty while clearing
	// the barrier cannot turn complete history into a terminal hold.
	ctx = recording(ctx)
	if e := advanceMediaProtection(ctx, c, j, id, mediaProtectionHold, mediaProtectionRetained, fault, "before-media-protection-retained-commit"); e != nil {
		return e
	}
	return advanceMediaProtection(ctx, c, j, id, mediaProtectionRetained, nil, fault, "before-media-protection-clear-commit")
}

func retainMediaProtection(ctx context.Context, c *catalogue, podcast string, values ...string) error {
	return retainMediaProtectionWithFault(ctx, c, podcast, nil, values...)
}

func retainMediaProtectionWithFault(ctx context.Context, c *catalogue, podcast string, fault acquisitionFault, values ...string) error {
	if len(values) == 0 {
		return nil
	}
	// Retention remains necessary even if the request was cancelled after a
	// redirect.
	ctx = recording(ctx)
	locators := make(map[string]bool, len(values))
	for _, v := range values {
		if v != "" {
			locators[v] = true
		}
	}
	if len(locators) == 0 {
		return nil
	}
	err := c.write(ctx, func(tx *sql.Tx) error {
		if e := retainPrivateLocators(ctx, tx, podcast, locators); e != nil {
			return e
		}
		return tripAcquisition(fault, "before-media-history-commit")
	})
	if err == nil {
		return nil
	}
	// A clean rollback does not imply lost history: the locator is still
	// available here. Retry once, preserving the original durable barrier.
	if e := c.write(ctx, func(tx *sql.Tx) error {
		if e := tripAcquisition(fault, "before-media-history-fallback-commit"); e != nil {
			return e
		}
		return retainPrivateLocators(ctx, tx, podcast, locators)
	}); e == nil {
		return nil
	} else if errors.Is(err, errXMLBounds) || errors.Is(err, errBudget) {
		// Bounded refusal means the actual locator context cannot be retained.
		// Preserve the existing privacy protection until it can be qualified.
		if writeErr := c.write(ctx, func(tx *sql.Tx) error {
			return restrictMediaContext(ctx, tx, podcast, "locator-unqualified")
		}); writeErr == nil {
			return err
		}
	}
	c.requireRecovery()
	return errCatalogueUncertain
}

// Record every checked destination before following it, including chains
// whose later request fails. Track callback failures separately because the
// checked transport deliberately returns sanitized outbound errors.
func mediaProtectionClient(ctx context.Context, c *catalogue, podcast string, client HTTPClient, fault acquisitionFault, incomplete *bool) HTTPClient {
	checked, ok := client.(*checkedClient)
	if !ok {
		return client
	}
	copy := *checked
	h := *checked.http
	prior := h.CheckRedirect
	h.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL == nil {
			*incomplete = true
			return errOutboundPolicy
		}
		if e := tripAcquisition(fault, "after-media-redirect-observed"); e != nil {
			*incomplete = true
			return e
		}
		if e := retainMediaProtectionWithFault(ctx, c, podcast, fault, req.URL.String()); e != nil {
			// Without uncertainty only this address is refused, and it is not
			// followed. The podcast is already protected accordingly.
			*incomplete = errors.Is(e, errCatalogueUncertain)
			return e
		}
		if prior != nil {
			return prior(req, via)
		}
		return checkedRedirect(req, via)
	}
	copy.http = &h
	return &copy
}

// Both acquisition and upstream repair use the same bounded, checked media
// stream. The caller holds podcast writer exclusion. Arm the intent before
// any request, and disarm it only after the entire observed redirect context
// has been durably retained. No raw or prepared file can exist at this point.
func receiveCatalogueRaw(ctx context.Context, r *archiveRoots, client HTTPClient, j *catalogueJob, id string, fault acquisitionFault) (*os.File, int64, string, mediaFamily, error) {
	return receiveCatalogueRawLimit(ctx, r, client, j, id, fault, maxEpisodeBytes)
}

func receiveCatalogueRawLimit(ctx context.Context, r *archiveRoots, client HTTPClient, j *catalogueJob, id string, fault acquisitionFault, limit int64) (*os.File, int64, string, mediaFamily, error) {
	c := r.catalogue
	if e := beginMediaProtection(ctx, c, j, id, fault); e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	failClosed := func() (*os.File, int64, string, mediaFamily, error) {
		c.requireRecovery()
		return nil, 0, "", mediaGeneric, errCatalogueUncertain
	}
	if e := tripAcquisition(fault, "after-media-protection-begin"); e != nil {
		return failClosed()
	}
	if e := advanceMediaProtection(recording(ctx), c, j, id, mediaProtectionArmed, mediaProtectionHold, fault, "before-media-protection-active-commit"); e != nil {
		return failClosed()
	}
	incomplete := false
	resp, fetchErr := fetchURL(mediaProtectionClient(ctx, c, j.podcast, limitAcquisitionWire(client, limit), fault, &incomplete), j.ep.EnclosureURL, 60*time.Minute)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if incomplete {
		return failClosed()
	}
	if fetchErr == nil {
		if resp == nil || resp.Body == nil {
			return failClosed()
		}
		// Validate response context even for rejected status, MIME or body.
		// Non-checked HTTP clients are only deterministic test seams.
		effective, e := mediaEffectiveLocators(resp, j.ep.EnclosureURL)
		if e != nil {
			return failClosed()
		}
		if len(effective) != 0 {
			if e = tripAcquisition(fault, "after-media-effective-observed"); e != nil {
				return failClosed()
			}
			if e = retainMediaProtectionWithFault(ctx, c, j.podcast, fault, effective...); e != nil {
				return failClosed()
			}
		}
	}
	if e := completeMediaProtection(ctx, c, j, id, fault); e != nil {
		return failClosed()
	}
	if fetchErr != nil {
		return nil, 0, "", mediaGeneric, safeFetchFailure(fetchErr)
	}
	// Always rebuild classification from the durable context after disarming.
	if e := c.read(ctx, func(conn *sql.Conn) error {
		return c.classify(ctx, conn, j.podcast, &j.meta)
	}); e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	declared, e := mediaResponseDeclaration(resp)
	if e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	if resp.ContentLength > limit {
		return nil, 0, "", mediaGeneric, incomingCapacityError(limit, maxEpisodeBytes)
	}
	raw, e := createAcquisitionRawWithFault(ctx, r, id, fault)
	if e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	complete := false
	defer func() {
		if !complete {
			_ = raw.Close()
		}
	}()
	h := sha256.New()
	var w io.Writer = io.MultiWriter(raw, h)
	if fault != nil {
		w = &firstWriteFault{w: w, fault: fault}
	}
	// Only private staging is written until the caller continues; the feed and
	// the already archived recordings stay available meanwhile.
	reclaim := lendPodcast(j.podcast)
	n, e := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	reclaim()
	closeErr := resp.Body.Close()
	if n > limit {
		return nil, 0, "", mediaGeneric, incomingCapacityError(limit, maxEpisodeBytes)
	}
	if e != nil || closeErr != nil || n <= 0 {
		return nil, 0, "", mediaGeneric, errBodyRead
	}
	if resp.ContentLength >= 0 && resp.ContentLength != n {
		return nil, 0, "", mediaGeneric, errMediaLength
	}
	// RSS enclosure size is advisory, not HTTP message framing. When a
	// complete, explicitly sized response disagrees, record the discrepancy
	// and still require the ordinary structural/tag/readback checks. Without
	// a transport length, retain the conservative mismatch refusal.
	j.transfer = proveTransfer(resp, n, j.ep.EnclosureLength)
	if j.ep.EnclosureLength > 0 && j.ep.EnclosureLength != n {
		if resp.ContentLength < 0 {
			return nil, 0, "", mediaGeneric, errMediaLength
		}
		slog.Warn("audio has a different size than the feed says", "reason", "advisory-length-mismatch", "podcast", publicID(j.podcast), "episode", j.id)
	}
	if e = tripAcquisition(fault, "after-raw-stream"); e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	if raw.Sync() != nil {
		return nil, 0, "", mediaGeneric, errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "after-raw-file-sync"); e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	complete = true
	j.receipt = newMediaReceipt(resp, j.ep.EnclosureURL, j.transfer)
	return raw, n, fmt.Sprintf("%x", h.Sum(nil)), declared, nil
}
