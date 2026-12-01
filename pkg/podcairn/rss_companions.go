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
}

// Bound a single consumer working set, independently of durable retention.
const maxRSSCompanionRefs = 50000

func companionIntegritySQL(version int, alias string) string {
	if version < 5 {
		return "1"
	}
	return "NOT EXISTS(SELECT 1 FROM companion_verifications cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status='mismatch')"
}

// One bounded catalogue pass, not one query per episode of an entire history.
func loadCompanionRSSRefs(ctx context.Context, c *catalogue, podcast string) (map[string][]companionRSSRef, error) {
	refs := map[string][]companionRSSRef{}
	e := c.read(ctx, func(q *sql.Conn) error {
		// Resolve eligibility once per episode. Seek the first single-valued
		// asset in publication order instead of ranking all historical bodies.
		rows, e := q.QueryContext(ctx, `WITH eligible(episode) AS MATERIALIZED (
 SELECT e.episode_id FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned'
 WHERE e.podcast_id=?1 AND `+rssEpisodeSQL+`
 UNION ALL SELECT NULL
), kinds(kind) AS (VALUES ('notes'),('chapters'),('artwork')), singles AS (
 SELECT (SELECT a.asset_id FROM companion_assets a WHERE a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind=k.kind AND a.state='retained' AND `+companionIntegritySQL(c.version, "a")+`
 ORDER BY a.generation DESC,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END,a.asset_id LIMIT 1) AS id
 FROM eligible e CROSS JOIN kinds k
), selected AS (
 SELECT a.episode_id,a.asset_id,a.kind,a.language,a.sha256,a.generation,a.mime FROM singles s JOIN companion_assets a ON a.asset_id=s.id
 UNION ALL SELECT a.episode_id,a.asset_id,a.kind,a.language,a.sha256,a.generation,a.mime FROM eligible e JOIN companion_assets a ON a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind='transcript' AND a.state='retained' AND `+companionIntegritySQL(c.version, "a")+`
) SELECT coalesce(episode_id,'') AS episode,asset_id,kind,language,sha256,generation,CASE WHEN mime='text/html' THEN 0 ELSE 1 END AS priority FROM selected ORDER BY episode,generation DESC,priority,asset_id LIMIT ?2`, podcast, maxRSSCompanionRefs+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var episode string
			var v companionRSSRef
			if e = rows.Scan(&episode, &v.id, &v.kind, &v.language, &v.hash, &v.generation, &v.priority); e != nil {
				return e
			}
			n++
			if n > maxRSSCompanionRefs {
				return errBudget
			}
			refs[episode] = append(refs[episode], v)
		}
		return rows.Err()
	})
	return refs, e
}

// A single-valued RSS field uses only one qualified version. Find older
// candidates on demand rather than loading every historic version into the
// response working set. The previous ordering is preserved exactly.
func nextCompanionRSSRef(ctx context.Context, c *catalogue, podcast, episode string, prev companionRSSRef) (companionRSSRef, error) {
	var v companionRSSRef
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,kind,language,sha256,generation,CASE WHEN mime='text/html' THEN 0 ELSE 1 END AS priority FROM companion_assets a WHERE podcast_id=? AND episode_id IS ? AND kind=? AND state='retained' AND `+companionIntegritySQL(c.version, "a")+` AND (generation<? OR (generation=? AND (CASE WHEN mime='text/html' THEN 0 ELSE 1 END>? OR (CASE WHEN mime='text/html' THEN 0 ELSE 1 END=? AND asset_id>?)))) ORDER BY generation DESC,priority,asset_id LIMIT 1`, podcast, dbText(episode), prev.kind, prev.generation, prev.generation, prev.priority, prev.priority, prev.id).Scan(&v.id, &v.kind, &v.language, &v.hash, &v.generation, &v.priority)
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
	key := companionProofKey{a.id, a.hash, contextKey}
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
	if c.workers >= 2 {
		delete(c.busy, key)
		d.mu.Unlock()
		return zero, errRSSProofIncomplete
	}
	c.workers++
	d.mu.Unlock()
	go func() {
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
	for _, a := range refs {
		if a.kind == "notes" && item.Description != "" || a.kind == "chapters" && item.Chapters != nil || a.kind == "artwork" && item.Artwork != nil {
			continue
		}
		p, e := d.companionProof(ctx, podcast, base, a, meta, contextKey)
		if e != nil {
			return e
		}
		for !p.allowed && a.kind != "transcript" {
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
		if !p.allowed {
			continue
		}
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
