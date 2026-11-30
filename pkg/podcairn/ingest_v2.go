package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
}

// Build a bounded complete redaction context. Never expose a partial context
// after overflow, and never erase the operational effect of unknown context.
func classifyCatalogue(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta) error {
	var unknown bool
	var filter string
	if e := q.QueryRowContext(ctx, `SELECT p.metadata_history_unknown OR p.index_history_unknown OR EXISTS(SELECT 1 FROM episodes WHERE podcast_id=p.podcast_id AND locator_history_unknown=1),p.filters FROM podcasts p WHERE podcast_id=?`, podcast).Scan(&unknown, &filter); e != nil {
		return e
	}
	f, e := decodeCatalogueFilters(filter)
	if e != nil {
		return e
	}
	m.descriptiveMetadata = !f.StrictMetadata
	if unknown {
		m.MetadataHistoryUnknown = true
		classifyMetadata(m, nil)
		return nil
	}
	// Every actual RSS GUID is retained as an immutable episode identity
	// or an unresolved/conflict observation in the same transaction as
	// private_locators. Neither history is pruned independently. Use these
	// roles, not URL spelling; a mixed-role value is always a GUID. Unknown
	// history still fails closed; the stored strict preference is retained.
	limit, byteLimit := redactionInputLimits(m.descriptiveMetadata)
	rows, e := q.QueryContext(ctx, `SELECT l.value, EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=l.podcast_id AND e.guid=l.value) OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=l.podcast_id AND o.identity_guid=l.value) FROM private_locators l WHERE l.podcast_id=? ORDER BY l.value LIMIT ?`, podcast, limit+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	idx := &EpisodeIndex{}
	n := 0
	for rows.Next() {
		var value string
		var guid bool
		if e = rows.Scan(&value, &guid); e != nil {
			return e
		}
		n += len(value)
		if n > byteLimit || len(idx.Episodes) >= limit {
			classifyMetadata(m, nil)
			return nil
		}
		if guid {
			idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: value})
		} else {
			idx.Episodes = append(idx.Episodes, EpisodeEntry{EnclosureURL: value})
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if e = rows.Close(); e != nil {
		return e
	}
	classifyMetadata(m, idx)
	return nil
}

func nextCatalogueJob(ctx context.Context, c *catalogue, podcast string) (catalogueJob, error) {
	return nextCatalogueJobAfter(ctx, c, podcast, 0)
}

func nextCatalogueJobAfter(ctx context.Context, c *catalogue, podcast string, after uint32) (catalogueJob, error) {
	var j catalogueJob
	e := c.read(ctx, func(conn *sql.Conn) error {
		var pub string
		if e := conn.QueryRowContext(ctx, `SELECT e.episode_id,e.podcast_id,p.folder_name,p.publisher,p.source_generation,p.generation,e.ordinal,p.source_url,p.title,p.author,p.image_url,e.title,coalesce(e.published,''),e.current_locator,coalesce(e.advisory_length,0),coalesce(pc.exact_name,'') FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims pc ON pc.episode_id=e.episode_id WHERE e.podcast_id=? AND e.phase='pending' AND e.error_code IS NULL AND e.ordinal IS NOT NULL AND e.current_locator IS NOT NULL AND e.locator_source_generation=p.source_generation AND p.accepted_generation=p.generation AND p.accepted_source_generation=p.source_generation AND p.paused=0 AND p.held_reason IS NULL AND p.metadata_history_unknown=0 AND p.index_history_unknown=0 AND NOT EXISTS(SELECT 1 FROM episodes u WHERE u.podcast_id=p.podcast_id AND u.locator_history_unknown=1) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND e.ordinal>? ORDER BY e.ordinal LIMIT 1`, podcast, after).Scan(&j.id, &j.podcast, &j.folder, &j.publisher, &j.source, &j.generation, &j.ordinal, &j.meta.FeedURL, &j.meta.Title, &j.meta.Author, &j.meta.ImageURL, &j.ep.Title, &pub, &j.ep.EnclosureURL, &j.ep.EnclosureLength, &j.reserved); e != nil {
			return e
		}
		j.meta.SourceGeneration = uint64(j.source)
		j.ep.PubDate, _ = time.Parse(time.RFC3339Nano, pub)
		return classifyCatalogue(ctx, conn, podcast, &j.meta)
	})
	return j, e
}

func catalogueFilename(ctx context.Context, r *archiveRoots, j catalogueJob) (string, error) {
	return qualifiedCatalogueFilename(ctx, r, j, mediaForFormat("mp3"))
}
func qualifiedCatalogueFilename(ctx context.Context, r *archiveRoots, j catalogueJob, q qualifiedMedia) (string, error) {
	if !validQualifiedMedia(q.format, q.tagStatus, "episode"+q.extension) {
		return "", errMediaHeld
	}
	if j.reserved != "" {
		return j.reserved, nil
	}
	date := "undated"
	if !j.ep.PubDate.IsZero() {
		date = j.ep.PubDate.UTC().Format("2006-01-02")
	}
	slug := sanitizeName(episodeLabel(&j.meta, &j.ep), "episode", 100)
	base := date + "-" + publicText(&j.meta, slug, "episode")
	// Snapshot occupied stems once, including unowned filesystem entries and
	// retained claims for absent files. A large undated or same-title backlog
	// must not exhaust an arbitrary small collision-suffix limit.
	dir, e := openChildDir(r.media, j.folder)
	if e != nil {
		return "", e
	}
	defer dir.Close()
	entries, e := dir.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return "", errBudget
	}
	occupied := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		occupied[claimStem(entry.Name())] = true
	}
	e = r.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, e := c.QueryContext(ctx, `SELECT claim_key,stem_key FROM path_claims WHERE podcast_id=? UNION SELECT claim_key,stem_key FROM path_aliases WHERE podcast_id=? LIMIT ?`, j.podcast, j.podcast, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			count++
			if count > maxDirectoryEntries {
				return errBudget
			}
			var key, stem string
			if e = rows.Scan(&key, &stem); e != nil {
				return e
			}
			occupied[claimStem(key)] = true
			occupied[stem] = true
		}
		return rows.Err()
	})
	if e != nil {
		return "", e
	}
	for i := 1; i <= len(occupied)+1; i++ {
		name := base + q.extension
		if i > 1 {
			name = fmt.Sprintf("%s-%d%s", base, i, q.extension)
		}
		if len(name) > 180 {
			return "", errOccupied
		}
		if !occupied[claimStem(name)] {
			return name, nil
		}
	}
	return "", errOccupied
}

// Actual checked stream, raw hash, exclusively owned scratch and final tag
// readback. Only a fully prepared final inode enters the publication protocol.
// Caller holds the podcast's writer exclusion and a worst-case disk budget.
func ingestCatalogueEpisode(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob) error {
	return ingestCatalogueEpisodeWithFault(ctx, r, client, j, nil)
}
func ingestCatalogueEpisodeWithFault(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, fault acquisitionFault) (result error) {
	id, e := beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	if e != nil {
		return e
	}
	// Every failed acquisition must leave a durably resolved or held intent.
	// If contention, cancellation or another error prevents proving that state,
	// stop the writer and let startup reconcile under the exclusive root locks.
	defer func() {
		if result == nil {
			return
		}
		v, check := loadAcquisitionIntent(ctx, r.catalogue, id)
		if errors.Is(check, sql.ErrNoRows) || check == nil && v.hold != "" {
			return
		}
		r.catalogue.requireRecovery()
		result = errors.Join(result, errCatalogueUncertain)
	}()
	err := streamCatalogueEpisodeWithFault(ctx, r, client, j, id, fault)
	if err == nil {
		return nil
	}
	// Preserve uncertain commits/namespace operations; recovery must reopen.
	if errors.Is(err, errCatalogueUncertain) || ctx.Err() != nil {
		return err
	}
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	if e != nil || v.phase != "acquiring" || v.hold != "" {
		return err
	}
	if e = finishAcquisition(ctx, r, id, nil); e != nil {
		return e
	}
	if errors.Is(err, errMediaHeld) || errors.Is(err, errOccupied) {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='held',error_code=? WHERE episode_id=? AND phase='pending'`, failureReason(err), j.id))
		}); e != nil {
			return e
		}
	}
	return err
}
func streamCatalogueEpisode(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, id string) error {
	return streamCatalogueEpisodeWithFault(ctx, r, client, j, id, nil)
}
func streamCatalogueEpisodeWithFault(ctx context.Context, r *archiveRoots, client HTTPClient, j catalogueJob, id string, fault acquisitionFault) error {
	raw, n, rawHash, declared, e := receiveCatalogueRaw(ctx, r, client, &j, id, fault)
	if e != nil {
		return e
	}
	defer raw.Close()
	stage, e := createAcquisitionStageWithFault(ctx, r, id, fault)
	if e != nil {
		return e
	}
	defer stage.Close()
	tagCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	qualified, e := qualifyCatalogueMedia(tagCtx, stage, raw, n, declared, j, fault)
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
	if e = prepareQualifiedAcquisition(ctx, r, id, name, rawHash, qualified, fault); e != nil {
		return e
	}
	return finishAcquisition(ctx, r, id, fault)
}

// Keep config/journal and media/scratch reservations in the same conservative
// ledger when they share a physical device. Independent devices have
// independent capacity and reserved counters.
func reserveCatalogueJob(r *archiveRoots) (func(), error) {
	release, e := reserveSharedDisk(r.media, 3*maxEpisodeBytes)
	if e != nil {
		return nil, e
	}
	configRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		release()
		return nil, e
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
// acquisition authority. The existing private history is backed up and
// restored with the archive; accepted_items/current_locator stay unchanged.
func retainMediaProtection(ctx context.Context, c *catalogue, podcast string, values ...string) error {
	if len(values) == 0 {
		return nil
	}
	// Retention remains necessary even if the request was cancelled after a
	// redirect. Bound the cleanup independently of the network request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	locators := make(map[string]bool, len(values))
	for _, v := range values {
		if v != "" {
			locators[v] = true
		}
	}
	if len(locators) == 0 {
		return nil
	}
	err := c.write(ctx, func(tx *sql.Tx) error { return retainPrivateLocators(ctx, tx, podcast, locators) })
	if err == nil {
		return nil
	}
	// Never discard earlier history or expose a partially known context on
	// overflow. The irreversible existing unknown-history flag also disables
	// distribution and prevents new acquisitions until reconciled.
	fallback, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if e := c.write(fallback, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(fallback, `UPDATE podcasts SET metadata_history_unknown=1 WHERE podcast_id=?`, podcast))
	}); e != nil {
		c.requireRecovery()
		return errCatalogueUncertain
	}
	return err
}

// Give each checked media request a private redirect callback. Record the
// bounded destination before following it, including chains whose later
// request fails. Do not mutate the shared HTTP client or relax its policy.
func mediaProtectionClient(ctx context.Context, c *catalogue, podcast string, client HTTPClient) HTTPClient {
	checked, ok := client.(*checkedClient)
	if !ok {
		return client
	}
	copy := *checked
	h := *checked.http
	prior := h.CheckRedirect
	h.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL == nil {
			return errOutboundPolicy
		}
		if e := retainMediaProtection(ctx, c, podcast, req.URL.String()); e != nil {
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

// Both acquisition and repair use the same bounded, checked media stream.
func receiveCatalogueRaw(ctx context.Context, r *archiveRoots, client HTTPClient, j *catalogueJob, id string, fault acquisitionFault) (*os.File, int64, string, mediaFamily, error) {
	resp, e := fetchURL(mediaProtectionClient(ctx, r.catalogue, j.podcast, client), j.ep.EnclosureURL, 60*time.Minute)
	if e != nil {
		return nil, 0, "", mediaGeneric, safeFetchFailure(e)
	}
	defer resp.Body.Close()
	// Retain effective context even for rejected status, MIME or incomplete
	// body. Non-checked HTTP clients are only deterministic test seams.
	effective, e := mediaEffectiveLocators(resp, j.ep.EnclosureURL)
	if e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	if len(effective) != 0 {
		if e = retainMediaProtection(ctx, r.catalogue, j.podcast, effective...); e != nil {
			return nil, 0, "", mediaGeneric, e
		}
		if e = r.catalogue.read(ctx, func(conn *sql.Conn) error {
			return classifyCatalogue(ctx, conn, j.podcast, &j.meta)
		}); e != nil {
			return nil, 0, "", mediaGeneric, e
		}
	}
	declared, e := mediaResponseDeclaration(resp)
	if e != nil {
		return nil, 0, "", mediaGeneric, e
	}
	if resp.ContentLength > maxEpisodeBytes || j.ep.EnclosureLength > maxEpisodeBytes {
		return nil, 0, "", mediaGeneric, errBodyLimit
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
	n, e := io.Copy(w, io.LimitReader(resp.Body, maxEpisodeBytes+1))
	closeErr := resp.Body.Close()
	if e != nil || closeErr != nil || n <= 0 {
		return nil, 0, "", mediaGeneric, errBodyRead
	}
	if n > maxEpisodeBytes {
		return nil, 0, "", mediaGeneric, errBodyLimit
	}
	if resp.ContentLength >= 0 && resp.ContentLength != n {
		return nil, 0, "", mediaGeneric, errMediaLength
	}
	// RSS enclosure size is advisory, not HTTP message framing. When a
	// complete, explicitly sized response disagrees, record the discrepancy
	// and still require the ordinary structural/tag/readback checks. Without
	// a transport length, retain the conservative mismatch refusal.
	if j.ep.EnclosureLength > 0 && j.ep.EnclosureLength != n {
		if resp.ContentLength < 0 {
			return nil, 0, "", mediaGeneric, errMediaLength
		}
		slog.Warn("media enclosure size differs from complete response", "reason", "advisory-length-mismatch", "podcast", publicID(j.podcast), "episode", j.id)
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
	return raw, n, fmt.Sprintf("%x", h.Sum(nil)), declared, nil
}
