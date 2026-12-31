package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"time"
)

// A fresh accepted observation may bring a correction before the periodic
// refresh is due. An unchanged file is asked for again after as long as it has
// been kept: new files are the ones that get corrected, and asking for every
// file of a large archive every day would only burden the publisher's server.
// A failed refresh retains the old version and its independent retry delay.
const (
	companionRefreshInterval = 24 * time.Hour
	companionRefreshLongest  = 30 * 24 * time.Hour
)

// The pictures of old show notes do not change.
func companionRefreshDelay(kind string, kept time.Duration) time.Duration {
	if kind == noteImageKind {
		return 100 * 365 * 24 * time.Hour
	}
	return min(max(kept, companionRefreshInterval), companionRefreshLongest)
}

// A retained file is written once, so its modification time says since when it
// has been kept. Without a usable time the file counts as new.
func (f *intentFile) keptFor(now time.Time) time.Duration {
	if f == nil {
		return 0
	}
	s, e := f.file.Stat()
	if e != nil {
		return 0
	}
	return now.Sub(s.ModTime())
}

func recordExternalDeclaration(ctx context.Context, tx feedMutationQuery, key string, a companionAsset, hint string, migration ...bool) error {
	preserve := len(migration) > 0 && migration[0]
	var deferMigration bool
	if preserve && a.kind != "wavpack-correction" {
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets ca WHERE ca.podcast_id=? AND ca.episode_id IS ? AND ca.kind=? AND ca.mime=? AND ca.language=? AND ca.parent_id IS ? AND ca.state='retained' AND `+deliverableCompanionSQL("ca")+`)`, a.podcast, dbText(a.episode), a.kind, a.mime, a.language, dbText(a.parent)).Scan(&deferMigration); e != nil {
			return e
		}
	}
	id, e := companionDeclarationID(ctx, tx, key)
	if errors.Is(e, sql.ErrNoRows) {
		id, e = newCompanionID()
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,hint,migration_deferred) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, key, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), a.source, a.generation, hint, deferMigration); e != nil {
			return e
		}
		// A pending placeholder is not retained content. A collision with any
		// previous asset fails rather than overwriting or adopting that asset.
		_, e = tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state) VALUES(?,?,?,?,?,?,?,?,?,?,'pending')`, id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), a.source, a.generation)
		return e
	}
	if e != nil {
		return e
	}
	// Verify the exact publisher tuple, not just its recognition fingerprint.
	if e = exactlyOne(tx.ExecContext(ctx, `UPDATE companion_declarations SET next_at=CASE WHEN ?12 AND current_id IS NOT NULL AND EXISTS(SELECT 1 FROM companion_assets ca WHERE ca.asset_id=companion_declarations.current_id AND ca.state='retained' AND `+deliverableCompanionSQL("ca")+`) AND (source_generation!=?1 OR hint!=?3) THEN max(next_at,?13) WHEN source_generation!=?1 OR hint!=?3 THEN 0 ELSE next_at END,retry_at=CASE WHEN source_generation!=?1 THEN 0 ELSE retry_at END,etag=CASE WHEN source_generation!=?1 THEN '' ELSE etag END,last_modified=CASE WHEN source_generation!=?1 THEN '' ELSE last_modified END,migration_deferred=CASE WHEN ?14 AND current_id IS NULL AND (source_generation!=?1 OR hint!=?3) THEN 1 ELSE migration_deferred END,source_generation=?1,generation=?2,hint=?3 WHERE declaration_id=?4 AND podcast_id=?5 AND episode_id IS ?6 AND kind=?7 AND locator=?8 AND mime=?9 AND language=?10 AND parent_id IS ?11`, a.source, a.generation, hint, id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), preserve, time.Now().Add(companionRefreshInterval).UnixMilli(), deferMigration)); e != nil {
		return e
	}
	var current string
	if e = tx.QueryRowContext(ctx, `SELECT coalesce(current_id,'') FROM companion_declarations WHERE declaration_id=?`, id).Scan(&current); e != nil {
		return e
	}
	if current == "" {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=CASE WHEN source_generation!=? THEN 0 ELSE retry_at END,source_generation=?,generation=? WHERE asset_id=? AND state='pending' AND podcast_id=? AND episode_id IS ? AND kind=? AND locator=? AND mime=? AND language=? AND parent_id IS ?`, a.source, a.source, a.generation, id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent)))
	}

	// Merely observing a declaration again does not change content recency.
	// The current pointer remains valid until a positive body/304 observation.
	if a.kind == "chapters" {
		return refreshChildDeclarations(ctx, tx, current, a.source, a.generation)
	}
	return nil
}

func refreshChildDeclarations(ctx context.Context, tx feedMutationQuery, parent string, source, generation int64) error {
	// An old chapter document is not new-source authority. Only fetching the
	// actual document again may authorize its child locators in a new source.
	if _, e := tx.ExecContext(ctx, `UPDATE companion_declarations SET generation=? WHERE parent_id=? AND source_generation=?`, generation, parent, source); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET generation=? WHERE parent_id=? AND source_generation=? AND state='pending'`, generation, parent, source)
	return e
}

func companionJobSource() string {

	return `companion_declarations a LEFT JOIN companion_assets pending ON pending.asset_id=a.declaration_id AND pending.state='pending'`
}
func companionDueSQL() string {

	// Only initial acquisition survives withdrawal. Revalidation requires the
	// declaration to be present in the current accepted snapshot, including its
	// chapter parent. Retired and stale source/generation are excluded outside.
	return `(a.migration_deferred=0 AND ((` + companionFirstDueSQL() + `) OR (` + companionRefreshDueSQL() + `)))`
}

func companionFirstDueSQL() string {
	return `a.current_id IS NULL AND pending.state='pending' AND pending.retry_at<=?1`
}

func companionRefreshDueSQL() string {
	return `a.current_id IS NOT NULL AND a.kind!='` + audioKind + `' AND a.next_at<=?1 AND a.retry_at<=?1 AND ` + companionRefreshAuthoritySQL()
}

func companionRefreshAuthoritySQL() string {
	return `(a.generation=p.generation AND (a.parent_id IS NULL OR EXISTS(SELECT 1 FROM companion_declarations parent WHERE parent.current_id=a.parent_id AND parent.source_generation=p.source_generation AND parent.generation=p.generation) OR EXISTS(SELECT 1 FROM companion_assets parent WHERE parent.asset_id=a.parent_id AND parent.locator LIKE 'inline:%' AND parent.generation=p.generation)))`
}

// A stable retained association may have several distinct effective locators
// and source generations. Record both before advancing the current pointer.
func recordCompanionObservation(ctx context.Context, tx *sql.Tx, podcast, declaration, asset, effective string, source, generation int64) error {
	if _, e := tx.ExecContext(ctx, `INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,?,podcast_id,role_scope,mime,language FROM companion_declarations WHERE declaration_id=? AND podcast_id=? ON CONFLICT(declaration_id,asset_id) DO NOTHING`, asset, declaration, podcast); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO companion_versions(declaration_id,asset_id,podcast_id,source_generation,effective,first_generation,last_generation) VALUES(?,?,?,?,?,?,?) ON CONFLICT(declaration_id,asset_id,source_generation,effective) DO UPDATE SET last_generation=max(last_generation,excluded.last_generation)`, declaration, asset, podcast, source, effective, generation, generation)
	return e
}

func acceptCompanionNotModified(ctx context.Context, r *archiveRoots, a companionAsset, p feedControl, resp *http.Response) error {
	if a.current == "" || a.validators == (FeedValidators{}) || resp.Request == nil || resp.Request.URL == nil || resp.Request.URL.String() != a.locator || resp.Request.Header.Get("If-None-Match") != a.validators.ETag || resp.Request.Header.Get("If-Modified-Since") != a.validators.LastModified || resp.Body.Close() != nil {
		return errOutboundFetch
	}
	c := r.catalogue
	// A changed encoding header on a 304 is not evidence that the old body
	// has that interpretation. Preserve the old version and require a fresh
	// complete response instead of perpetuating the now ambiguous validator.
	if a.kind == "transcript" {
		header := resp.Header.Get("Content-Type")
		// A type-only header may also change the recorded interpretation.
		// An omitted header says nothing about the previous representation.
		if header != "" {
			proposed, he := transcriptResponseMIME(a.mime, header)
			var stored string
			if e := c.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT coalesce((SELECT mime FROM companion_representation_mimes WHERE asset_id=?),'')`, a.current).Scan(&stored)
			}); e != nil {
				return e
			}
			changed := proposed != stored
			if _, params, e := mime.ParseMediaType(header); e == nil && params["charset"] == "" {
				previous := stored
				if previous == "" {
					previous = a.mime
				}
				next := proposed
				if next == "" {
					next = a.mime
				}
				pt, _, _ := mime.ParseMediaType(previous)
				nt, _, _ := mime.ParseMediaType(next)
				changed = !equivalentTranscriptMIME(pt, nt)
			}
			if he != nil || changed {
				if e := c.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_declarations SET etag='',last_modified='' WHERE declaration_id=? AND source_generation=? AND generation=? AND current_id=?`, a.id, a.source, a.generation, a.current))
				}); e != nil {
					return e
				}
				return errOutboundFetch
			}
		}
	}
	fileBacked := false
	var baseline companionFileClaim
	var kept time.Duration

	v, e := companionClaim(ctx, c, a.podcast, a.current)
	if e == nil {
		fileBacked = true
		baseline = v
		d, e := protectedDirectory(ctx, r, a.podcast, false)
		if e != nil {
			return errAcquisitionHeld
		}
		defer d.Close()
		f, e := inspectIntentFile(d, companionFilename(v.id))
		if e != nil {
			return e
		}
		defer f.close()
		if !exactCompanionFile(ctx, f, v.size, v.hash) {
			return otherFile(f)
		}
		kept = f.keptFor(time.Now())
	} else if !errors.Is(e, sql.ErrNoRows) {
		return e
	}

	return c.write(ctx, func(tx *sql.Tx) error {
		now, e := loadFeedControl(ctx, tx, a.podcast)
		if e != nil {
			return e
		}
		if !now.current(feedScope{requested: p.locator, source: p.source, generation: p.generation}) || now.hash != p.hash {
			return errAcquisitionHeld
		}
		// A 304 acknowledges only a verified retained baseline, not a new body.
		var body []byte
		var hash, storage string
		if e = tx.QueryRowContext(ctx, `SELECT body,sha256,storage_kind FROM companion_assets WHERE asset_id=? AND state='retained'`, a.current).Scan(&body, &hash, &storage); e != nil {
			return e
		}
		if fileBacked && (storage != "file" || hash != baseline.hash || body != nil) || !fileBacked && (storage != "inline" || catalogueDigest(body) != hash) {
			return errAcquisitionHeld
		}
		if _, e = tx.ExecContext(ctx, `UPDATE companion_assets SET generation=? WHERE asset_id=? AND generation<?`, a.generation, a.current, a.generation); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE companion_versions SET last_generation=? WHERE declaration_id=? AND asset_id=? AND source_generation=? AND effective=? AND last_generation<?`, a.generation, a.id, a.current, a.source, a.locator, a.generation); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_declarations SET next_at=?,retry_at=0,failed_at=NULL,failures=0,failure_state='none' WHERE declaration_id=? AND source_generation=? AND generation=? AND current_id=?`, catalogueDeadline(time.Now().Add(companionRefreshDelay(a.kind, kept))), a.id, a.source, a.generation, a.current))
	})
}

// chapterPicture checks the file of a picture of a chapter from opening it on.
func (d *rssDelivery) chapterPicture(ctx context.Context, checks *feedChecks, podcast, id, hash string) error {
	start := time.Now()
	v, e := companionClaim(ctx, d.roots.catalogue, podcast, id)
	if e != nil {
		return e
	}
	if v.hash != hash {
		return errAcquisitionHeld
	}
	dir, e := d.extraFolder(ctx, podcast, id)
	if e != nil {
		return e
	}
	f, e := d.openExtra(dir, podcast, id, v.hash, v.size)
	dir.Close()
	if e != nil {
		return e
	}
	defer f.close()
	if e = d.exactPicture(ctx, checks, podcast, f, v, start); e != nil {
		return e
	}
	if e = d.settled(f, servablePicture(ctx, f, hash)); e != nil {
		return e
	}
	return d.keepExactPicture(ctx, checks, podcast, v, f)
}

// Chapter-local artwork is attached to a particular retained chapter version.
// Prefer the declaration's current image, then older safe exact originals.
func (d *rssDelivery) qualifiedChapterArtwork(ctx context.Context, podcast, parent, key string) (string, error) {
	var declaration string
	var id string
	var previous string
	r := d.roots
	ctx = r.withPictureResults(ctx, podcast)
	checks := feedChecksOf(ctx)
	unfit := func(e error) {
		if ctx.Value(feedWorkKey{}) != nil {
			d.noteWithheld(podcast, chapterArtKind, "", e)
		}
	}
	for {
		var body []byte
		var hash, storage string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {

			// Select metadata first to avoid sorting large image BLOBs.
			if previous == "" {
				if e := q.QueryRowContext(ctx, `SELECT declaration_id,coalesce(current_id,'') FROM companion_declarations WHERE recognition_key=? AND podcast_id=? AND parent_id=? AND kind='chapter-art'`, key, podcast, parent).Scan(&declaration, &id); e != nil {
					return e
				}

			} else {
				// Historical fallback is needed only if the preferred derivative cannot
				// be qualified. Iterate by stable version identity, not body size.
				e := q.QueryRowContext(ctx, `SELECT a.asset_id FROM companion_assets a WHERE a.podcast_id=? AND a.parent_id=? AND a.state='retained' AND a.asset_id>? AND EXISTS(SELECT 1 FROM companion_version_links v WHERE v.asset_id=a.asset_id AND v.declaration_id=?) AND NOT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.declaration_id=? AND d.current_id=a.asset_id) AND `+deliverableCompanionSQL("a")+` ORDER BY a.asset_id LIMIT 1`, podcast, parent, previous, declaration, declaration).Scan(&id)
				if e != nil {
					return e
				}
			}
			return q.QueryRowContext(ctx, `SELECT body,sha256,storage_kind FROM companion_assets a WHERE asset_id=? AND podcast_id=? AND parent_id=? AND state='retained' AND `+deliverableCompanionSQL("a"), id, podcast, parent).Scan(&body, &hash, &storage)
		})
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return "", e
		}
		if e == nil && storage == "file" {
			if checks.unopenedExtra(ctx, id, hash, pictureFacts) {
				return id, nil
			}
			_, ce := startingAgain(func() (struct{}, error) {
				return struct{}{}, d.chapterPicture(ctx, checks, podcast, id, hash)
			})
			if ce == nil {
				return id, nil
			}
			if !refused(ce) && (previous == "" || !unseen(ce)) {
				return "", ce // an older one takes its place only if it is unfit
			}
			if unseen(ce) {
				leftOutNow(ctx)
			}
			if refused(ce) && !errors.Is(ce, sql.ErrNoRows) {
				unfit(ce)
			}
		}
		if e == nil && storage == "inline" && catalogueDigest(body) != hash {
			unfit(errRSSDigestMismatch)
		} else if e == nil && storage == "inline" {
			if e = checkPicture(ctx, pictureServable, hash, errCover, func() error {
				_, e := safeCoverBounded(ctx, body, maxCompanionBytes)
				return e
			}); e == nil {
				return id, nil
			} else if unseen(e) && previous == "" || !unseen(e) && !errors.Is(e, errCover) {
				return "", e
			} else if unseen(e) {
				leftOutNow(ctx)
			} else {
				unfit(e)
			}
		}
		if (declaration == "" || previous != "") && errors.Is(e, sql.ErrNoRows) {
			return "", sql.ErrNoRows
		}
		if previous == "" {
			previous = " "
		} else {
			previous = id
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
}
