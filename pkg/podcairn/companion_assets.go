package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const podcastNamespace = "https://podcastindex.org/namespace/1.0"
const maxCompanionBytes int64 = 5 << 20
const maxCompanionsPerPodcast = 50000

type companionDeclaration struct{ Kind, URL, MIME, Language string }
type companionAsset struct {
	id, podcast, episode, kind, locator, mime, language, parent, hash, effective string
	source, generation                                                           int64
	body                                                                         []byte
}

func companionURL(base, raw string) string {
	if len(raw) == 0 || len(raw) > maxLocatorBytes {
		return ""
	}
	u, e := url.Parse(raw)
	if e != nil {
		return ""
	}
	b, e := url.Parse(base)
	if e != nil {
		return ""
	}
	v := b.ResolveReference(u)
	if validateLocator(v) != nil {
		return ""
	}
	return v.String()
}
func companionID(podcast, episode, kind, locator, mime, language, parent string) string {
	return catalogueDigest([]byte(strings.Join([]string{podcast, episode, kind, locator, mime, language, parent}, "\x00")))
}

type companionBatch struct {
	count    int
	locators map[string]bool
}

func newCompanionBatch(ctx context.Context, tx *sql.Tx, podcast string) (*companionBatch, error) {
	b := &companionBatch{locators: map[string]bool{}}
	e := tx.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE podcast_id=?`, podcast).Scan(&b.count)
	return b, e
}
func markCompanionLimit(ctx context.Context, tx *sql.Tx, podcast string) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO companion_limits VALUES(?) ON CONFLICT DO NOTHING`, podcast)
	return e
}
func recordCompanion(ctx context.Context, tx *sql.Tx, batch *companionBatch, podcast, episode string, source, generation int64, base string, d companionDeclaration, parent string, inline []byte) error {
	if len(d.URL) > maxLocatorBytes || len(d.MIME) > 128 || len(d.Language) > 64 || int64(len(inline)) > maxCompanionBytes {
		if e := restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
			return e
		}
		return markCompanionLimit(ctx, tx, podcast)
	}
	locator := companionURL(base, d.URL)
	state := "pending"
	var body any
	var digest any
	if d.Kind == "notes" {
		if len(inline) == 0 {
			return nil
		}
		state = "retained"
		body = inline
		digest = catalogueDigest(inline)
		locator = "inline:" + digest.(string)
	} else if locator == "" {
		state = "unavailable"
		locator = d.URL
	}
	id := companionID(podcast, episode, d.Kind, locator, d.MIME, d.Language, parent)
	var exists bool
	if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE asset_id=?)`, id).Scan(&exists); e != nil {
		return e
	}
	if !exists && batch.count >= maxCompanionsPerPodcast {
		// Retain disclosure context even when no further asset claim fits.
		if d.Kind != "notes" && locator != "" {
			batch.locators[locator] = true
		}
		return markCompanionLimit(ctx, tx, podcast)
	}
	if !exists {
		batch.count++
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(asset_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation`, id, podcast, dbText(episode), d.Kind, locator, d.MIME, d.Language, dbText(parent), source, generation, state, body, digest); e != nil {
		return e
	}
	if d.Kind == "chapters" {
		if _, e := tx.ExecContext(ctx, `UPDATE companion_assets SET source_generation=?,generation=? WHERE parent_id=?`, source, generation, id); e != nil {
			return e
		}
	}
	if d.Kind != "notes" && locator != "" {
		batch.locators[locator] = true
	}
	return nil
}
func recordEpisodeCompanions(ctx context.Context, tx *sql.Tx, batch *companionBatch, podcast, episode string, source, generation int64, base string, item RSSItem) error {
	var ds []companionDeclaration
	if item.CompanionOverflow {
		if e := restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
			return e
		}
		if e := markCompanionLimit(ctx, tx, podcast); e != nil {
			return e
		}
	}
	if item.CompanionJSON != "" {
		if e := json.Unmarshal([]byte(item.CompanionJSON), &ds); e != nil || len(ds) > maxCompanionsPerPodcast {
			return errXMLBounds
		}
	}
	if item.ITunesImage.Href != "" {
		ds = append(ds, companionDeclaration{Kind: "artwork", URL: item.ITunesImage.Href})
	}
	for _, d := range ds {
		if d.Kind != "chapters" && d.Kind != "transcript" && d.Kind != "artwork" {
			return errXMLBounds
		}
		if e := recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, d, "", nil); e != nil {
			return e
		}
	}
	return recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, companionDeclaration{Kind: "notes", MIME: "text/plain"}, "", []byte(item.Description))
}
func recordShowCompanions(ctx context.Context, tx *sql.Tx, batch *companionBatch, podcast string, source, generation int64, base string, ch RSSChannel) error {
	for _, u := range []string{ch.Image.URL, ch.ITunesImage} {
		if u != "" {
			if e := recordCompanion(ctx, tx, batch, podcast, "", source, generation, base, companionDeclaration{Kind: "artwork", URL: u}, "", nil); e != nil {
				return e
			}
		}
	}
	return recordCompanion(ctx, tx, batch, podcast, "", source, generation, base, companionDeclaration{Kind: "notes", MIME: "text/plain"}, "", []byte(ch.Description))
}

type podcastChapter struct {
	Start float64  `json:"startTime"`
	End   *float64 `json:"endTime,omitempty"`
	Title string   `json:"title,omitempty"`
	Image string   `json:"img,omitempty"`
	URL   string   `json:"url,omitempty"`
}
type podcastChapters struct {
	Version  string           `json:"version"`
	Chapters []podcastChapter `json:"chapters"`
}

func parsePodcastChapters(body []byte) (podcastChapters, error) {
	var doc podcastChapters
	if int64(len(body)) > maxCompanionBytes || !utf8.Valid(body) || json.Unmarshal(body, &doc) != nil || len(doc.Chapters) == 0 || len(doc.Chapters) > 10000 {
		return doc, errMediaHeld
	}
	last := -1.0
	for _, ch := range doc.Chapters {
		if math.IsNaN(ch.Start) || math.IsInf(ch.Start, 0) || ch.Start < 0 || ch.Start <= last || ch.End != nil && (*ch.End < ch.Start || math.IsNaN(*ch.End) || math.IsInf(*ch.End, 0)) || len(ch.Image) > maxLocatorBytes || len(ch.URL) > maxLocatorBytes || len(ch.Title) > maxMediaNoteBytes {
			return doc, errMediaHeld
		}
		last = ch.Start
	}
	return doc, nil
}

// SQLite is the durable private owner of these bounded ancillary originals.
// A failed fetch never changes an audio episode's phase or deletes a prior asset.
func acquireCompanion(ctx context.Context, r *archiveRoots, client HTTPClient, podcast string, budget *passBudget) (bool, error) {
	if r.catalogue.version < 4 {
		return true, nil
	}
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	var a companionAsset
	var p feedControl
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		p, e = loadFeedControl(ctx, q, podcast)
		if e != nil {
			return e
		}
		s := feedScope{requested: p.locator, effective: p.effective, source: p.source, generation: p.generation}
		if !p.current(s) || !p.accepted(s) {
			return sql.ErrNoRows
		}
		limited, e := capacityLimited(ctx, q, podcast)
		if e != nil {
			return e
		}
		if limited {
			return sql.ErrNoRows
		}
		return q.QueryRowContext(ctx, `SELECT asset_id,coalesce(episode_id,''),kind,locator,mime,language,coalesce(parent_id,''),source_generation,generation FROM companion_assets WHERE podcast_id=? AND state='pending' AND retry_at<=? AND source_generation=? AND generation=? AND (episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=companion_assets.episode_id AND e.phase='archived')) ORDER BY retry_at,asset_id LIMIT 1`, podcast, time.Now().Unix(), p.source, p.generation).Scan(&a.id, &a.episode, &a.kind, &a.locator, &a.mime, &a.language, &a.parent, &a.source, &a.generation)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return true, nil
	}
	if e != nil {
		return false, e
	}
	a.podcast = podcast
	if !budget.attempt() {
		return false, errBudget
	}
	release, e := reserveSharedDisk(r.config, 4*maxCompanionBytes+64<<20)
	if e != nil {
		return false, e
	}
	defer release()
	fail := func(err error) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		retry := time.Now().Add(5 * time.Minute)
		var hf *mediaHTTPFailure
		if errors.As(err, &hf) && hf.retryAt.After(retry) {
			retry = hf.retryAt
		}
		e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=? WHERE asset_id=? AND state='pending' AND generation=?`, retry.Unix(), a.id, a.generation))
		})
		if e != nil {
			return false, e
		}
		return false, err
	}
	if !validNewLocator(a.locator) {
		return fail(errOutboundPolicy)
	}
	resp, e := fetchAncillary(ctx, r.catalogue, client, podcast, a.locator, time.Minute)
	if e != nil {
		return fail(safeFetchFailure(e))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fail(upstreamHTTPFailure(resp))
	}
	if resp.ContentLength > maxCompanionBytes || resp.Uncompressed || resp.Header.Get("Content-Range") != "" || resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return fail(errBodyLimit)
	}
	b, e := readBounded(resp.Body, maxCompanionBytes)
	ce := resp.Body.Close()
	if e != nil || ce != nil || len(b) == 0 || resp.ContentLength >= 0 && int64(len(b)) != resp.ContentLength {
		return fail(errBodyRead)
	}
	effective := a.locator
	if resp.Request != nil && resp.Request.URL != nil {
		effective = resp.Request.URL.String()
	}
	if !validNewLocator(effective) {
		return fail(errOutboundPolicy)
	}
	var chapters podcastChapters
	switch a.kind {
	case "artwork", "chapter-art":
		if _, e = safeCover(b); e != nil {
			return fail(e)
		}
	case "chapters":
		chapters, e = parsePodcastChapters(b)
		if e != nil {
			return fail(e)
		}
	case "transcript":
		if !utf8.Valid(b) {
			return fail(errMediaHeld)
		}
	default:
		return fail(errMediaHeld)
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		now, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if !now.current(feedScope{requested: p.locator, source: p.source, generation: p.generation}) || now.hash != p.hash {
			return errAcquisitionHeld
		}
		if e = retainPrivateLocators(ctx, tx, podcast, map[string]bool{effective: true}); e != nil {
			return e
		}
		batch, e := newCompanionBatch(ctx, tx, podcast)
		if e != nil {
			return e
		}
		for _, ch := range chapters.Chapters {
			if ch.Image != "" {
				if e = recordCompanion(ctx, tx, batch, podcast, a.episode, a.source, a.generation, effective, companionDeclaration{Kind: "chapter-art", URL: ch.Image}, a.id, nil); e != nil {
					return e
				}
			}
		}
		if e = retainPrivateLocators(ctx, tx, podcast, batch.locators); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET body=?,sha256=?,effective=?,state='retained',retry_at=0 WHERE asset_id=? AND state='pending' AND generation=?`, b, catalogueDigest(b), effective, a.id, a.generation))
	})
	return false, e
}

func companionContent(ctx context.Context, r *archiveRoots, podcast, id, base string, classified ...*PodcastMeta) ([]byte, string, error) {
	var a companionAsset
	var meta PodcastMeta
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		if len(classified) == 1 {
			meta = *classified[0]
		} else {
			meta, e = catalogueMeta(ctx, q, podcast)
			if e != nil {
				return e
			}
			if e = classifyCatalogue(ctx, q, podcast, &meta); e != nil {
				return e
			}
		}
		return q.QueryRowContext(ctx, `SELECT a.kind,a.body,a.sha256,coalesce(a.effective,''),coalesce(a.episode_id,''),a.mime FROM companion_assets a WHERE a.asset_id=? AND a.podcast_id=? AND a.state='retained' AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND `+rssEpisodeSQL+`))`, id, podcast).Scan(&a.kind, &a.body, &a.hash, &a.effective, &a.episode, &a.mime)
	})
	if e != nil || int64(len(a.body)) > maxCompanionBytes || catalogueDigest(a.body) != a.hash {
		return nil, "", errAcquisitionHeld
	}
	p := passthroughMetadata{ctx: ctx, meta: &meta}
	switch a.kind {
	case "artwork", "chapter-art":
		b, e := safeCover(a.body)
		return b, "image/jpeg", e
	case "transcript":
		// Timing arrows in plain subtitle formats are syntax, not markup.
		// Any other markup or unsafe descriptive content remains private.
		typ, _, _ := mime.ParseMediaType(a.mime)
		text := string(a.body)
		if typ == "text/vtt" || typ == "application/x-subrip" || typ == "text/srt" {
			if typ == "text/vtt" && !strings.HasPrefix(text, "WEBVTT") {
				return nil, "", errMediaHeld
			}
			if !strings.Contains(text, " --> ") || !p.notes(strings.ReplaceAll(text, " --> ", " ")) {
				return nil, "", errMediaHeld
			}
			if typ != "text/vtt" {
				typ = "application/x-subrip"
			}
			return a.body, typ, nil
		}
		if !p.notes(text) {
			return nil, "", errMediaHeld
		}
		return a.body, "text/plain; charset=utf-8", nil
	case "notes":
		if !p.notes(string(a.body)) {
			return nil, "", errMediaHeld
		}
		return a.body, "text/plain; charset=utf-8", nil
	case "chapters":
		doc, e := parsePodcastChapters(a.body)
		if e != nil {
			return nil, "", e
		}
		for i := range doc.Chapters {
			ch := &doc.Chapters[i]
			if !p.notes(ch.Title) {
				return nil, "", errMediaHeld
			}
			if ch.URL != "" && !p.notes(ch.URL) {
				ch.URL = ""
			}
			if ch.Image != "" {
				loc := companionURL(a.effective, ch.Image)
				asset := companionID(podcast, a.episode, "chapter-art", loc, "", "", id)
				ch.Image = ""
				if loc != "" {
					var ready bool
					e = r.catalogue.read(ctx, func(q *sql.Conn) error {
						return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE asset_id=? AND parent_id=? AND state='retained')`, asset, id).Scan(&ready)
					})
					if e != nil {
						return nil, "", e
					}
					if ready {
						ch.Image = base + "/asset/" + asset
					}
				}
			}
		}
		b, e := json.Marshal(doc)
		return b, "application/json+chapters", e
	}
	return nil, "", errMediaHeld
}
func serveCompanion(ctx context.Context, d *rssDelivery, w http.ResponseWriter, r *http.Request, podcast, id string, unlock func()) {
	b, m, e := companionContent(ctx, d.roots, podcast, id, d.origin+"/archive/"+podcast)
	unlock()
	if e != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", m)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	sw := &rssStreamWriter{ResponseWriter: w, controller: http.NewResponseController(w), ctx: ctx}
	if sw.deadline() != nil {
		return
	}
	http.ServeContent(sw, r, "asset", time.Time{}, bytes.NewReader(b))
}

// Limit the advertised set to qualified, retained assets. Original versions
// remain owned in the catalogue even when they are not selected for RSS.
func addCompanionRSS(ctx context.Context, r *archiveRoots, podcast, episode, base string, item *rssItem, meta *PodcastMeta) error {
	type ref struct{ id, kind, language string }
	var refs []ref
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT asset_id,kind,language FROM companion_assets WHERE podcast_id=? AND episode_id IS ? AND state='retained' AND kind!='chapter-art' ORDER BY generation DESC,asset_id`, podcast, dbText(episode))
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v ref
			if e = rows.Scan(&v.id, &v.kind, &v.language); e != nil {
				return e
			}
			refs = append(refs, v)
		}
		return rows.Err()
	})
	if e != nil {
		return e
	}
	for _, a := range refs {
		if a.kind == "notes" && item.Description != "" || a.kind == "chapters" && item.Chapters != nil || a.kind == "artwork" && item.Artwork != nil {
			continue
		}
		b, m, e := companionContent(ctx, r, podcast, a.id, base, meta)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e != nil {
			continue
		}
		link := base + "/asset/" + a.id
		switch a.kind {
		case "notes":
			item.Description = string(b)
		case "chapters":
			item.Chapters = &rssAssetRef{URL: link, MIME: m}
		case "artwork":
			item.Artwork = &rssAssetImage{Href: link}
		case "transcript":
			lang := a.language
			if !validCompanionLanguage(lang) || !(&passthroughMetadata{ctx: ctx, meta: meta}).text(lang) {
				lang = ""
			}
			item.Transcripts = append(item.Transcripts, rssAssetRef{URL: link, MIME: m, Language: lang})
		}
	}
	return nil
}

func validCompanionLanguage(s string) bool {
	if len(s) > 35 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// A retry is independent of the next upstream feed refresh. Only the exact
// accepted source generation is eligible, and never a paused subscription.
func dueCompanionPodcasts(ctx context.Context, c *catalogue, now time.Time) ([]string, error) {
	if c.version < 4 {
		return nil, nil
	}
	var ids []string
	e := c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT DISTINCT a.podcast_id FROM companion_assets a JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.state='pending' AND a.retry_at<=? AND p.paused=0 AND p.held_reason IS NULL AND p.accepted_generation=p.generation AND p.accepted_source_generation=p.source_generation AND a.generation=p.generation AND a.source_generation=p.source_generation AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=a.episode_id AND e.phase='archived'))`, now.Unix())
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, e
}
