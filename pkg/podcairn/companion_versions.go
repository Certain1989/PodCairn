package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"time"
)

// A fresh accepted observation may bring a correction before the periodic
// refresh is due. Unchanged declarations are rechecked at most daily; a failed
// refresh retains the old version and its independent retry delay.
const companionRefreshInterval = 24 * time.Hour

func recordExternalDeclaration(ctx context.Context, tx *sql.Tx, a companionAsset, hint string) error {
	if _, e := tx.ExecContext(ctx, `INSERT INTO companion_declarations(declaration_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,hint) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(declaration_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,hint=excluded.hint,next_at=CASE WHEN companion_declarations.source_generation!=excluded.source_generation OR companion_declarations.hint!=excluded.hint THEN 0 ELSE companion_declarations.next_at END,retry_at=CASE WHEN companion_declarations.source_generation!=excluded.source_generation THEN 0 ELSE companion_declarations.retry_at END,etag=CASE WHEN companion_declarations.source_generation!=excluded.source_generation THEN '' ELSE companion_declarations.etag END,last_modified=CASE WHEN companion_declarations.source_generation!=excluded.source_generation THEN '' ELSE companion_declarations.last_modified END`, a.id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), a.source, a.generation, hint); e != nil {
		return e
	}
	var current string
	if e := tx.QueryRowContext(ctx, `SELECT coalesce(current_id,'') FROM companion_declarations WHERE declaration_id=?`, a.id).Scan(&current); e != nil {
		return e
	}
	if current == "" {
		_, e := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state) VALUES(?,?,?,?,?,?,?,?,?,?,'pending') ON CONFLICT(asset_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,retry_at=CASE WHEN companion_assets.source_generation!=excluded.source_generation THEN 0 ELSE companion_assets.retry_at END WHERE companion_assets.state='pending'`, a.id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), a.source, a.generation)
		return e
	}
	// Merely observing a declaration again does not change content recency.
	// The current pointer remains valid until a positive body/304 observation.
	if a.kind == "chapters" {
		return refreshChildDeclarations(ctx, tx, current, a.source, a.generation)
	}
	return nil
}

func refreshChildDeclarations(ctx context.Context, tx *sql.Tx, parent string, source, generation int64) error {
	// An old chapter document is not new-source authority. Only fetching the
	// actual document again may authorize its child locators in a new source.
	if _, e := tx.ExecContext(ctx, `UPDATE companion_declarations SET generation=? WHERE parent_id=? AND source_generation=?`, generation, parent, source); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET generation=? WHERE parent_id=? AND source_generation=? AND state='pending'`, generation, parent, source)
	return e
}

func companionJobSource(version int) string {
	if version < 6 {
		return `companion_assets a`
	}
	return `companion_declarations a LEFT JOIN companion_assets pending ON pending.asset_id=a.declaration_id AND pending.state='pending'`
}
func companionDueSQL(version int) string {
	if version < 6 {
		return `a.state='pending' AND a.retry_at<=?`
	}
	// Only initial acquisition survives withdrawal. Revalidation requires the
	// declaration to be present in the current accepted snapshot, including its
	// chapter parent. Retired and stale source/generation are excluded outside.
	return `((a.current_id IS NULL AND pending.retry_at<=?1) OR (a.current_id IS NOT NULL AND a.generation=p.generation AND a.next_at<=?1 AND a.retry_at<=?1 AND (a.parent_id IS NULL OR EXISTS(SELECT 1 FROM companion_declarations parent WHERE parent.current_id=a.parent_id AND parent.source_generation=p.source_generation AND parent.generation=p.generation) OR EXISTS(SELECT 1 FROM companion_assets parent WHERE parent.asset_id=a.parent_id AND parent.locator LIKE 'inline:%' AND parent.generation=p.generation))))`
}

// Reuse a previously retained, byte-identical version within the same
// episode/representation. A chapter document also binds its effective base;
// identical JSON under different bases can declare different images/links.
// This query never treats a digest alone as authority to replace bytes.
func retainCompanionVersion(ctx context.Context, tx *sql.Tx, version int, a companionAsset, body []byte, effective string, validators FeedValidators) (string, error) {
	hash := catalogueDigest(body)
	var id string
	var previous []byte
	e := tx.QueryRowContext(ctx, `SELECT asset_id,body FROM companion_assets a WHERE podcast_id=? AND episode_id IS ? AND kind=? AND mime=? AND language=? AND parent_id IS ? AND sha256=? AND state='retained' AND (kind!='chapters' OR effective=?)`+companionRepresentationMatch(version, "a")+` ORDER BY asset_id LIMIT 1`, a.podcast, dbText(a.episode), a.kind, a.mime, a.language, dbText(a.parent), hash, effective, a.representation).Scan(&id, &previous)
	if e == nil && !bytes.Equal(body, previous) {
		return "", errMediaHeld
	}
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	if errors.Is(e, sql.ErrNoRows) {
		if a.current == "" {
			id = a.id
			if e = exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET body=?,sha256=?,effective=?,state='retained',retry_at=0 WHERE asset_id=? AND state='pending' AND generation=?`, body, hash, effective, id, a.generation)); e != nil {
				return "", e
			}
		} else {
			id = companionVersionID(a, hash, effective)
			if _, e = tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256,effective) VALUES(?,?,?,?,?,?,?,?,?,?,'retained',?,?,?)`, id, a.podcast, dbText(a.episode), a.kind, a.locator, a.mime, a.language, dbText(a.parent), a.source, a.generation, body, hash, effective); e != nil {
				return "", e
			}
		}
		if a.representation != "" {
			if _, e = tx.ExecContext(ctx, `INSERT INTO companion_representation_mimes VALUES(?,?)`, id, a.representation); e != nil {
				return "", e
			}
		}
	} else {
		if a.current == "" && id != a.id {
			// Only the never-retained placeholder may disappear. The declaration and
			// all its observed effective locators remain in the version association.
			if e = exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=? AND state='pending'`, a.id)); e != nil {
				return "", e
			}
		}
		if _, e = tx.ExecContext(ctx, `UPDATE companion_assets SET generation=? WHERE asset_id=? AND generation<?`, a.generation, id, a.generation); e != nil {
			return "", e
		}
	}
	if _, e = tx.ExecContext(ctx, `INSERT INTO companion_versions VALUES(?,?,?,?,?,?) ON CONFLICT(declaration_id,asset_id,source_generation,effective) DO UPDATE SET last_generation=excluded.last_generation WHERE companion_versions.last_generation<excluded.last_generation`, a.id, id, a.source, effective, a.generation, a.generation); e != nil {
		return "", e
	}
	if effective != a.locator {
		validators = FeedValidators{}
	}
	e = exactlyOne(tx.ExecContext(ctx, `UPDATE companion_declarations SET current_id=?,next_at=?,retry_at=0,etag=?,last_modified=? WHERE declaration_id=? AND source_generation=? AND generation=? AND current_id IS ?`, id, time.Now().Add(companionRefreshInterval).Unix(), validators.ETag, validators.LastModified, a.id, a.source, a.generation, dbText(a.current)))
	return id, e
}

func acceptCompanionNotModified(ctx context.Context, r *archiveRoots, a companionAsset, p feedControl, resp *http.Response) error {
	if a.current == "" || a.validators == (FeedValidators{}) || resp.Request == nil || resp.Request.URL == nil || resp.Request.URL.String() != a.locator || resp.Request.Header.Get("If-None-Match") != a.validators.ETag || resp.Request.Header.Get("If-Modified-Since") != a.validators.LastModified || resp.Body.Close() != nil {
		return errOutboundFetch
	}
	c := r.catalogue
	// A changed encoding header on a 304 is not evidence that the old body
	// has that interpretation. Preserve the old version and require a fresh
	// complete response instead of perpetuating the now ambiguous validator.
	if c.version >= 11 && a.kind == "transcript" {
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
	if c.version >= 8 {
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
				return errAcquisitionHeld
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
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
		var hash string
		if e = tx.QueryRowContext(ctx, `SELECT body,sha256 FROM companion_assets WHERE asset_id=? AND state='retained'`, a.current).Scan(&body, &hash); e != nil {
			return e
		}
		if fileBacked && (hash != baseline.hash || len(body) != 0) || !fileBacked && catalogueDigest(body) != hash {
			return errAcquisitionHeld
		}
		if _, e = tx.ExecContext(ctx, `UPDATE companion_assets SET generation=? WHERE asset_id=? AND generation<?`, a.generation, a.current, a.generation); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE companion_versions SET last_generation=? WHERE declaration_id=? AND asset_id=? AND source_generation=? AND effective=? AND last_generation<?`, a.generation, a.id, a.current, a.source, a.locator, a.generation); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_declarations SET next_at=?,retry_at=0 WHERE declaration_id=? AND source_generation=? AND generation=? AND current_id=?`, time.Now().Add(companionRefreshInterval).Unix(), a.id, a.source, a.generation, a.current))
	})
}

// Chapter-local artwork is attached to a particular retained chapter version.
// Prefer the declaration's current image, then older safe exact originals.
func qualifiedChapterArtwork(ctx context.Context, r *archiveRoots, podcast, parent, declaration string) (string, error) {
	var id string
	var previous string
	for {
		var body []byte
		var hash string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			if r.catalogue.version < 6 {
				return q.QueryRowContext(ctx, `SELECT asset_id,body,sha256 FROM companion_assets a WHERE asset_id=? AND parent_id=? AND state='retained' AND `+companionIntegritySQL(r.catalogue.version, "a"), declaration, parent).Scan(&id, &body, &hash)
			}
			// Select metadata first to avoid sorting large image BLOBs.
			if previous == "" {
				e := q.QueryRowContext(ctx, `SELECT current_id FROM companion_declarations WHERE declaration_id=? AND podcast_id=? AND parent_id=? AND current_id IS NOT NULL`, declaration, podcast, parent).Scan(&id)
				if errors.Is(e, sql.ErrNoRows) {
					id = declaration
				} else if e != nil {
					return e
				}
			} else {
				// Historical fallback is needed only if the preferred derivative cannot
				// be qualified. Iterate by stable version identity, not body size.
				e := q.QueryRowContext(ctx, `SELECT a.asset_id FROM companion_assets a WHERE a.podcast_id=? AND a.parent_id=? AND a.state='retained' AND a.asset_id>? AND EXISTS(SELECT 1 FROM companion_versions v WHERE v.asset_id=a.asset_id AND v.declaration_id=?) AND NOT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.declaration_id=? AND d.current_id=a.asset_id) AND `+companionIntegritySQL(r.catalogue.version, "a")+` ORDER BY a.asset_id LIMIT 1`, podcast, parent, previous, declaration, declaration).Scan(&id)
				if e != nil {
					return e
				}
			}
			return q.QueryRowContext(ctx, `SELECT body,sha256 FROM companion_assets a WHERE asset_id=? AND podcast_id=? AND parent_id=? AND state='retained' AND `+companionIntegritySQL(r.catalogue.version, "a"), id, podcast, parent).Scan(&body, &hash)
		})
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return "", e
		}
		if e == nil && r.catalogue.version >= 8 && len(body) == 0 {
			v, ce := companionClaim(ctx, r.catalogue, podcast, id)
			if ce == nil {
				d, ce := protectedDirectory(ctx, r, podcast, false)
				if ce == nil {
					f, ce := inspectIntentFile(d, companionFilename(id))
					d.Close()
					if ce == nil && v.hash == hash && exactCompanionFile(ctx, f, v.size, v.hash) {
						_, ce = largeArtwork(ctx, f, true)
						f.close()
						if ce == nil {
							return id, nil
						}
						if !errors.Is(ce, errCover) {
							return "", ce
						}
					} else {
						f.close()
					}
				}
			} else if !errors.Is(ce, sql.ErrNoRows) {
				return "", ce
			}
		}
		if e == nil && catalogueDigest(body) == hash {
			if _, e = safeCoverBounded(body, maxCompanionBytes); e == nil {
				return id, nil
			} else if !errors.Is(e, errCover) {
				return "", e
			}
		}
		if r.catalogue.version < 6 || previous != "" && errors.Is(e, sql.ErrNoRows) {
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
