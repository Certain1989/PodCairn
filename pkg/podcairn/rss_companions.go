package podcairn

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

type companionRSSRef struct {
	id, kind, language, hash string
	generation               int64
	priority                 int
	preferred, damaged, file bool
	transcriptRoot           string
}

// Bound a single consumer working set, independently of durable retention.
const maxRSSCompanionRefs = 50000

func companionIntegritySQL(version int, alias string) string {
	if version < 5 {
		return "1"
	}
	base := "NOT EXISTS(SELECT 1 FROM companion_verifications cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status!='verified')"
	if version >= 8 {
		base += " AND NOT EXISTS(SELECT 1 FROM companion_file_observations cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status!='verified')"
	}
	if version >= 9 {
		base += " AND NOT EXISTS(SELECT 1 FROM companion_file_repairs cr WHERE cr.asset_id=" + alias + ".asset_id AND cr.phase IN ('approved','cleanup'))"
	}
	return base
}

// One bounded catalogue pass, not one query per episode of an entire history.
// Tracked content versions are preferred only when a declaration still points
// at them. Untracked rows include inline notes/chapters and legacy evidence.
func preferredCompanionSQL(version int, alias string) string {
	if version < 6 {
		return "1"
	}
	return `(` + alias + `.kind='notes' OR EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=` + alias + `.asset_id) OR NOT EXISTS(SELECT 1 FROM companion_versions v WHERE v.asset_id=` + alias + `.asset_id))`
}

func loadCompanionRSSRefs(ctx context.Context, c *catalogue, podcast string) (map[string][]companionRSSRef, error) {
	refs := map[string][]companionRSSRef{}
	e := c.read(ctx, func(q *sql.Conn) error {
		base := `SELECT a.asset_id FROM companion_assets a WHERE a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind=k.kind AND a.state='retained' AND ` + companionIntegritySQL(c.version, "a")
		order := ` ORDER BY a.generation DESC,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END,a.asset_id LIMIT 1`
		single := `(` + base + order + `)`
		if c.version >= 6 {
			single = `coalesce((` + base + ` AND ` + preferredCompanionSQL(c.version, "a") + order + `),` + single + `)`
		}
		// Transcript representations are independent declarations, not each
		// historical version of one declaration. Keep the current pointer even
		// when damaged so a qualified prior version can be selected below.
		transcripts := companionIntegritySQL(c.version, "a")
		if c.version >= 6 {
			transcripts = preferredCompanionSQL(c.version, "a")
		}
		rows, e := q.QueryContext(ctx, `WITH eligible(episode) AS MATERIALIZED (
 SELECT e.episode_id FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned'
 WHERE e.podcast_id=?1 AND `+rssEpisodeSQL+`
 UNION ALL SELECT NULL
), kinds(kind) AS (VALUES ('notes'),('chapters'),('artwork')), singles AS (
 SELECT `+single+` AS id FROM eligible e CROSS JOIN kinds k
), selected AS (
 SELECT a.episode_id,a.asset_id,a.kind,a.language,a.sha256,a.generation,a.mime FROM singles s JOIN companion_assets a ON a.asset_id=s.id
 UNION ALL SELECT a.episode_id,a.asset_id,a.kind,a.language,a.sha256,a.generation,a.mime FROM eligible e JOIN companion_assets a ON a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind='transcript' AND a.state='retained' AND `+transcripts+`
) SELECT coalesce(a.episode_id,'') AS episode,a.asset_id,a.kind,a.language,a.sha256,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,`+preferredCompanionSQL(c.version, "a")+`,NOT (`+companionIntegritySQL(c.version, "a")+`),`+companionFileFlag(c.version, "a")+` FROM selected a ORDER BY episode,generation DESC,priority,asset_id LIMIT ?2`, podcast, maxRSSCompanionRefs+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var episode string
			var v companionRSSRef
			if e = rows.Scan(&episode, &v.id, &v.kind, &v.language, &v.hash, &v.generation, &v.priority, &v.preferred, &v.damaged, &v.file); e != nil {
				return e
			}
			n++
			if n > maxRSSCompanionRefs {
				return errBudget
			}
			if v.kind == "transcript" {
				v.transcriptRoot = v.id
			}
			refs[episode] = append(refs[episode], v)
		}
		return rows.Err()
	})
	return refs, e
}

// Seek the next qualified candidate without materializing obsolete bodies.
// A current pointer has precedence over all historical versions, even when
// a corrected body was received within the same feed generation.
func nextCompanionRSSRef(ctx context.Context, c *catalogue, podcast, episode string, prev companionRSSRef) (companionRSSRef, error) {
	var v companionRSSRef
	e := c.read(ctx, func(q *sql.Conn) error {
		base := `SELECT a.asset_id,a.kind,a.language,a.sha256,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,` + preferredCompanionSQL(c.version, "a") + `,` + companionFileFlag(c.version, "a") + ` FROM companion_assets a WHERE a.podcast_id=?1 AND a.episode_id IS ?2 AND a.kind=?3 AND a.state='retained' AND ` + companionIntegritySQL(c.version, "a")
		keyset := ` AND (a.generation<?4 OR (a.generation=?4 AND (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END>?5 OR (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END=?5 AND a.asset_id>?6))))`
		order := ` ORDER BY a.generation DESC,priority,a.asset_id LIMIT 1`
		args := []any{podcast, dbText(episode), prev.kind, prev.generation, prev.priority, prev.id}
		seek := func(query string, params ...any) error {
			return q.QueryRowContext(ctx, query+order, params...).Scan(&v.id, &v.kind, &v.language, &v.hash, &v.generation, &v.priority, &v.preferred, &v.file)
		}
		if c.version < 6 || prev.kind == "notes" {
			return seek(base+keyset, args...)
		}
		if prev.kind == "transcript" {
			// All declarations sharing the same current content are considered. No
			// unrelated transcript is substituted for a failed representation.
			scope := ` AND a.asset_id!=?7 AND EXISTS(SELECT 1 FROM companion_versions v JOIN companion_declarations d ON d.declaration_id=v.declaration_id WHERE d.current_id=?7 AND v.asset_id=a.asset_id)`
			if prev.id != prev.transcriptRoot {
				scope += keyset
			}
			e := seek(base+scope, append(args, prev.transcriptRoot)...)
			v.transcriptRoot = prev.transcriptRoot
			return e
		}
		preferred := preferredCompanionSQL(c.version, "a")
		if prev.preferred {
			e := seek(base+` AND `+preferred+keyset, args...)
			if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			return seek(base+` AND NOT `+preferred, args[:3]...)
		}
		return seek(base+` AND NOT `+preferred+keyset, args...)
	})
	return v, e
}

type companionProofKey struct{ id, hash, context string }
type companionProof struct {
	key           companionProofKey
	allowed       bool
	mime, excerpt string
	checked       time.Time
}
type companionProofCache struct {
	entries map[companionProofKey]*list.Element
	order   list.List
	busy    map[companionProofKey]bool
	workers int
}

const rssNotePreviewBytes = 512

// Bound memory independently of companion body sizes. Two complete podcasts'
// maximum asset counts fit; LRU avoids linear eviction scans on interleaving.
const rssCompanionProofLimit = 2 * maxRSSCompanionRefs

func (d *rssDelivery) companionProof(ctx context.Context, podcast, base string, a companionRSSRef, meta *PodcastMeta, contextKey string) (companionProof, error) {
	physicalKey := ""
	if a.file {
		v, e := openCompanionFilePresentation(ctx, d.roots, podcast, a.id, meta)
		if errors.Is(e, errMediaHeld) || errors.Is(e, errAcquisitionHeld) || errors.Is(e, sql.ErrNoRows) {
			return companionProof{}, nil
		}
		if e != nil {
			return companionProof{}, e
		}
		physicalKey = v.key
		v.f.close()
	}
	key := companionProofKey{a.id, a.hash, contextKey + "\x00" + physicalKey}
	zero := companionProof{key: key}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	d.mu.Lock()
	c := &d.companionProofs
	if c.entries == nil {
		c.entries = map[companionProofKey]*list.Element{}
		c.busy = map[companionProofKey]bool{}
	}
	if entry := c.entries[key]; entry != nil {
		p := entry.Value.(companionProof)
		if p.allowed || time.Since(p.checked) < time.Minute {
			c.order.MoveToFront(entry)
			d.mu.Unlock()
			return p, nil
		}
		delete(c.entries, key)
		c.order.Remove(entry)
	}
	if c.busy[key] {
		d.mu.Unlock()
		return zero, errRSSProofIncomplete
	}
	c.busy[key] = true
	d.mu.Unlock()
	qualify := func(work context.Context) (companionProof, error) {
		p := zero
		if a.file {
			v, e := openCompanionFilePresentation(work, d.roots, podcast, a.id, meta)
			if e == nil {
				defer v.f.close()
				if v.key != physicalKey {
					return p, errRSSProofIncomplete
				}
				_, p.mime, e = d.qualifyCompanionFile(work, v)
			}
			if errors.Is(e, errMediaHeld) || errors.Is(e, errAcquisitionHeld) || errors.Is(e, sql.ErrNoRows) || errors.Is(e, errRSSDigestMismatch) || errors.Is(e, errCover) {
				return p, nil
			}
			if e != nil {
				return p, e
			}
			p.allowed = true
			return p, nil
		}
		b, m, e := companionContent(work, d.roots, podcast, a.id, base, meta)
		if work.Err() != nil {
			return p, work.Err()
		}
		if errors.Is(e, errMediaHeld) || errors.Is(e, errAcquisitionHeld) || errors.Is(e, sql.ErrNoRows) || errors.Is(e, errCover) {
			return p, nil
		}
		if e != nil {
			return p, e
		}
		p.allowed = true
		p.mime = m
		if a.kind == "notes" {
			p.excerpt = string(b)
			if len(p.excerpt) > rssNotePreviewBytes {
				n := rssNotePreviewBytes
				for n > 0 && !utf8.RuneStart(p.excerpt[n]) {
					n--
				}
				p.excerpt = strings.TrimSpace(p.excerpt[:n]) + "…"
				p.excerpt += "\nFull notes: " + base + "/asset/" + a.id
			}
		}
		return p, nil
	}
	finish := func(p companionProof, e error) (companionProof, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(c.busy, key)
		if e != nil {
			return zero, e
		}
		p.checked = time.Now()
		for len(c.entries) >= rssCompanionProofLimit {
			last := c.order.Back()
			delete(c.entries, last.Value.(companionProof).key)
			c.order.Remove(last)
		}
		c.entries[key] = c.order.PushFront(p)
		return p, nil
	}
	p, e := qualify(ctx)
	if !errors.Is(e, context.DeadlineExceeded) {
		return finish(p, e)
	}
	// A pathological large transcript/image must not start from zero forever.
	if d.ctx.Err() != nil {
		return finish(zero, d.ctx.Err())
	}
	d.mu.Lock()
	if d.stopping || c.workers >= 2 {
		delete(c.busy, key)
		d.mu.Unlock()
		return zero, errRSSProofIncomplete
	}
	c.workers++
	d.proofDone.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.proofDone.Done()
		defer func() { d.mu.Lock(); c.workers--; d.mu.Unlock() }()
		work, cancel := context.WithTimeout(d.ctx, 2*time.Minute)
		defer cancel()
		p, e := qualify(work)
		_, _ = finish(p, e)
	}()
	return zero, errRSSProofIncomplete
}

// Preserve all originals privately. RSS shows a qualified bounded preview of
// long notes with an explicit authenticated link to the complete safe text.
func (d *rssDelivery) addCompanionRSS(ctx context.Context, podcast, base, episode string, refs []companionRSSRef, item *rssItem, meta *PodcastMeta, contextKey string) error {
	seen := map[string]bool{}
	for _, a := range refs {
		if a.kind == "notes" && item.Description != "" || a.kind == "chapters" && item.Chapters != nil || a.kind == "artwork" && item.Artwork != nil {
			continue
		}
		var p companionProof
		var e error
		if !a.damaged {
			p, e = d.companionProof(ctx, podcast, base, a, meta, contextKey)
			if e != nil {
				return e
			}
		}
		for !p.allowed && (a.kind != "transcript" || d.roots.catalogue.version >= 6) {
			a, e = nextCompanionRSSRef(ctx, d.roots.catalogue, podcast, episode, a)
			if errors.Is(e, sql.ErrNoRows) {
				break
			}
			if e != nil {
				return e
			}
			p, e = d.companionProof(ctx, podcast, base, a, meta, contextKey)
			if e != nil {
				return e
			}
		}
		if !p.allowed || seen[a.id] {
			continue
		}
		seen[a.id] = true
		link := base + "/asset/" + a.id
		switch a.kind {
		case "notes":
			item.Description = p.excerpt
		case "chapters":
			item.Chapters = &rssAssetRef{URL: link, MIME: p.mime}
		case "artwork":
			item.Artwork = &rssAssetImage{Href: link}
		case "transcript":
			lang := a.language
			if !validCompanionLanguage(lang) || !(&passthroughMetadata{ctx: ctx, meta: meta}).text(lang) {
				lang = ""
			}
			item.Transcripts = append(item.Transcripts, rssAssetRef{URL: link, MIME: p.mime, Language: lang})
		}
	}
	return nil
}
