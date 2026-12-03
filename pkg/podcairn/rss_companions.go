package podcairn

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

type companionRSSRef struct {
	id, kind, language, hash, role string
	generation                     int64
	priority                       int
	preferred, damaged, file       bool
	caption                        bool
	transcriptRoot                 string
	inlineBody                     []byte
}

// Historical working-set size, retained as an evidence-cache sizing unit and
// regression-test threshold. It is not a limit on the delivered history.
const maxRSSCompanionRefs = 50000
const rssCompanionPageSize = 4096
const rssCompanionInlineBytes = 1024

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

// Legacy rows have no source-role evidence; keep the prior description view only
// when no explicitly identified note role has been acquired.
func companionRoleSQL(alias string) string {
	return `CASE WHEN ` + alias + `.kind='chapters' AND ` + alias + `.mime='application/vnd.podlove.simple-chapters+json' THEN 'inline' WHEN ` + alias + `.kind='chapters' THEN 'external' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,25)='inline:notes:description:' THEN 'description' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,21)='inline:notes:summary:' THEN 'summary' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,21)='inline:notes:encoded:' THEN 'encoded' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,22)='inline:notes:metadata:' THEN 'metadata' ELSE 'legacy' END`
}

// A retained version can be shared by multiple declarations. Assert captions
// only when every current association explicitly has that role. Do not copy
// the current role onto an old historical fallback with no such association.
func captionDeclarationSQL(version int, alias string) string {
	if version < 15 {
		return "0"
	}
	return `(` + alias + `.kind='transcript' AND EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=` + alias + `.asset_id) AND NOT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=` + alias + `.asset_id AND NOT EXISTS(SELECT 1 FROM companion_caption_declarations c WHERE c.declaration_id=d.declaration_id)))`
}

type companionRSSRow struct {
	episode string
	ordinal int64
	ref     companionRSSRef
}

// Read a bounded page of the selected presentation, in archive order. In
// particular, do not materialize historical bodies or keep a catalogue cursor
// open while performing filesystem or consumer qualification. A nil selection
// is used by catalogue regression tests; production passes only the episodes
// in its current verified batch (or the explicit show-level selection).
func visitCompanionRSSRefs(ctx context.Context, c *catalogue, podcast string, episodes []string, visit func([]companionRSSRow) error, only ...[]string) error {
	cursor := companionRSSRow{ordinal: -1}
	filter := ""
	show := episodes == nil
	var ids []any
	if episodes != nil {
		for _, id := range episodes {
			if id == "" {
				show = true
			} else {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			filter = " AND 0"
		} else {
			var placeholders []string
			for i := range ids {
				placeholders = append(placeholders, "?"+strconv.Itoa(7+i))
			}
			filter = " AND e.episode_id IN (" + strings.Join(placeholders, ",") + ")"
		}
	}
	// Management can ask for membership of its bounded visible asset page.
	// Apply this predicate AFTER single-role and preferred-version selection;
	// filtering candidates earlier would incorrectly promote older versions.
	selectedFilter := ""
	if len(only) != 0 {
		if len(only[0]) == 0 {
			return nil
		}
		var placeholders []string
		for _, id := range only[0] {
			placeholders = append(placeholders, "?"+strconv.Itoa(7+len(ids)))
			ids = append(ids, id)
		}
		selectedFilter = " WHERE a.asset_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	showSQL := ""
	if show {
		showSQL = " UNION ALL SELECT NULL,0 WHERE ?2<=0"
	}
	assetSource := "companion_assets a"
	if c.version >= 5 {
		assetSource += " INDEXED BY companion_current_order"
	}
	// The role index permits an exact seek even when a missing role has
	// millions of obsolete versions. Older archives retain the same semantics
	// without requiring a schema change during offline observation.
	roleSource := assetSource
	historySource := "companion_assets n"
	if c.version >= 14 {
		roleSource = "companion_assets a INDEXED BY companion_role_order"
		historySource = "companion_assets n INDEXED BY companion_role_order"
	}
	base := func(src string) string {
		return `SELECT a.asset_id FROM ` + src + ` WHERE a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind=k.kind AND a.state='retained' AND ` + companionIntegritySQL(c.version, "a")
	}
	order := ` ORDER BY a.generation DESC,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END,a.asset_id LIMIT 1`
	selectOne := func(q string) string {
		single := `(` + q + order + `)`
		if c.version >= 6 {
			single = `coalesce((` + q + ` AND ` + preferredCompanionSQL(c.version, "a") + order + `),` + single + `)`
		}
		return single
	}
	roleBase := base(roleSource) + ` AND a.kind IN ('notes','chapters') AND ` + companionRoleSQL("a") + `=k.role AND (k.role!='legacy' OR NOT EXISTS(SELECT 1 FROM ` + historySource + ` WHERE n.podcast_id=?1 AND n.episode_id IS e.episode AND n.kind='notes' AND n.kind IN ('notes','chapters') AND ` + companionRoleSQL("n") + ` IN ('description','summary','encoded')))`
	single := `CASE WHEN k.kind IN ('notes','chapters') THEN ` + selectOne(roleBase) + ` ELSE ` + selectOne(base(assetSource)) + ` END`
	transcripts := companionIntegritySQL(c.version, "a")
	if c.version >= 6 {
		transcripts = preferredCompanionSQL(c.version, "a")
	}
	// Use the same keyset for selected single-valued and transcript rows. The
	// inner transcript predicate prevents rescanning an arbitrarily large
	// history prefix within one episode on every page.
	position := `(e.ordinal>?2 OR (e.ordinal=?2 AND coalesce(e.episode,'')>?3) OR (e.ordinal=?2 AND coalesce(e.episode,'')=?3 AND (a.generation<?4 OR (a.generation=?4 AND (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END>?5 OR (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END=?5 AND a.asset_id>?6))))))`
	query := `WITH eligible(episode,ordinal) AS MATERIALIZED (
 SELECT e.episode_id,e.ordinal FROM episodes e JOIN path_claims n ON n.podcast_id=?1 AND n.episode_id=e.episode_id AND n.reason='owned'
 WHERE e.podcast_id=?1 AND e.ordinal>=?2 AND ` + rssEpisodeSQL + filter + showSQL + `
), kinds(kind,role) AS (VALUES ('notes','description'),('notes','summary'),('notes','encoded'),('notes','legacy'),('notes','metadata'),('chapters','external'),('chapters','inline'),('artwork','')), singles AS (
 SELECT e.episode,e.ordinal,` + single + ` AS id FROM eligible e CROSS JOIN kinds k
), selected AS (
 SELECT e.episode,e.ordinal,a.asset_id FROM singles e JOIN companion_assets a ON a.asset_id=e.id WHERE ` + position + `
 UNION ALL SELECT e.episode,e.ordinal,a.asset_id FROM eligible e CROSS JOIN ` + assetSource + ` ON a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind='transcript' AND a.state='retained' AND ` + transcripts + ` WHERE ` + position + `
) SELECT coalesce(s.episode,'') AS episode,s.ordinal,a.asset_id,a.kind,a.language,a.sha256,` + companionRoleSQL("a") + `,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,` + preferredCompanionSQL(c.version, "a") + `,NOT (` + companionIntegritySQL(c.version, "a") + `),` + companionFileFlag(c.version, "a") + `,CASE WHEN a.kind='transcript' AND ` + companionRepresentationSQL(c.version, "a") + `='text/plain' AND length(a.body) BETWEEN 1 AND ` + strconv.Itoa(rssCompanionInlineBytes) + ` THEN a.body END,` + captionDeclarationSQL(c.version, "a") + ` FROM selected s JOIN companion_assets a ON a.asset_id=s.asset_id` + selectedFilter + ` ORDER BY s.ordinal,episode,a.generation DESC,priority,a.asset_id LIMIT ` + strconv.Itoa(rssCompanionPageSize)
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		var page []companionRSSRow
		args := append([]any{podcast, cursor.ordinal, cursor.episode, cursor.ref.generation, cursor.ref.priority, cursor.ref.id}, ids...)
		e := c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, query, args...)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var row companionRSSRow
				v := &row.ref
				if e = rows.Scan(&row.episode, &row.ordinal, &v.id, &v.kind, &v.language, &v.hash, &v.role, &v.generation, &v.priority, &v.preferred, &v.damaged, &v.file, &v.inlineBody, &v.caption); e != nil {
					return e
				}
				if v.kind == "transcript" {
					v.transcriptRoot = v.id
				}
				page = append(page, row)
			}
			return rows.Err()
		})
		if e != nil {
			return e
		}
		if len(page) == 0 {
			return nil
		}
		cursor = page[len(page)-1]
		if e = visit(page); e != nil {
			return e
		}
		if len(page) < rssCompanionPageSize {
			return nil
		}
	}
}

// Seek the next qualified candidate without materializing obsolete bodies.
// A current pointer has precedence over all historical versions, even when
// a corrected body was received within the same feed generation.
func nextCompanionRSSRef(ctx context.Context, c *catalogue, podcast, episode string, prev companionRSSRef) (companionRSSRef, error) {
	var v companionRSSRef
	e := c.read(ctx, func(q *sql.Conn) error {
		source := "companion_assets a"
		if c.version >= 14 && (prev.kind == "notes" || prev.kind == "chapters") {
			source += " INDEXED BY companion_role_order"
		}
		base := `SELECT a.asset_id,a.kind,a.language,a.sha256,` + companionRoleSQL("a") + `,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,` + preferredCompanionSQL(c.version, "a") + `,` + companionFileFlag(c.version, "a") + `,` + captionDeclarationSQL(c.version, "a") + ` FROM ` + source + ` WHERE a.podcast_id=?1 AND a.episode_id IS ?2 AND a.kind=?3 AND a.state='retained' AND ` + companionIntegritySQL(c.version, "a")
		keyset := ` AND (a.generation<?4 OR (a.generation=?4 AND (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END>?5 OR (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END=?5 AND a.asset_id>?6))))`
		order := ` ORDER BY a.generation DESC,priority,a.asset_id LIMIT 1`
		args := []any{podcast, dbText(episode), prev.kind, prev.generation, prev.priority, prev.id}
		seek := func(query string, params ...any) error {
			return q.QueryRowContext(ctx, query+order, params...).Scan(&v.id, &v.kind, &v.language, &v.hash, &v.role, &v.generation, &v.priority, &v.preferred, &v.file, &v.caption)
		}
		if prev.kind == "notes" || prev.kind == "chapters" {
			base += ` AND a.kind IN ('notes','chapters') AND ` + companionRoleSQL("a") + `=?7`
			args = append(args, prev.role)
			if prev.kind == "notes" || c.version < 6 {
				return seek(base+keyset, args...)
			}
			preferred := preferredCompanionSQL(c.version, "a")
			if prev.preferred {
				e := seek(base+` AND `+preferred+keyset, args...)
				if !errors.Is(e, sql.ErrNoRows) {
					return e
				}
				// Numbered parameters are fixed; use a role-only query with the
				// previous keyset values unused when switching to the historical tier.
				return seek(base+` AND NOT `+preferred, args...)
			}
			return seek(base+` AND NOT `+preferred+keyset, args...)
		}
		if c.version < 6 {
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
	entries   map[companionProofKey]*list.Element
	order     list.List
	busy      map[companionProofKey]bool
	workers   int
	noteBytes int
}

// Complete qualified notes may be large. Bound the total cached note bytes
// independently of the count of proofs; never truncate a delivered note.
const rssNoteCacheBytes = 16 << 20

// Bound evidence memory independently of companion body sizes. Eviction
// changes only proof work, not the catalogue selection or response size.
const rssCompanionProofLimit = 2 * maxRSSCompanionRefs

func (d *rssDelivery) companionProof(ctx context.Context, podcast, base string, a companionRSSRef, meta *PodcastMeta, contextKey string) (companionProof, error) {
	if !a.file {
		// The recorded digest is a baseline, not evidence that the current
		// BLOB still matches it. Small plain transcripts already carry their
		// bytes in the selected page. Read other bodies individually, bounded
		// by the existing per-original storage limit, before reusing a proof.
		body := a.inlineBody
		if len(body) == 0 {
			e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT CASE WHEN length(a.body) BETWEEN 1 AND ? THEN a.body END FROM companion_assets a WHERE a.asset_id=? AND a.podcast_id=? AND a.sha256=? AND a.state='retained' AND `+companionIntegritySQL(d.roots.catalogue.version, "a"), maxCompanionBytes, a.id, podcast, a.hash).Scan(&body)
			})
			if errors.Is(e, sql.ErrNoRows) {
				return companionProof{}, nil
			}
			if e != nil {
				return companionProof{}, e
			}
		}
		if len(body) == 0 || catalogueDigest(body) != a.hash {
			return companionProof{}, nil
		}
	}
	// Inline chapter XML contains child artwork links, unlike a proof that
	// a parent document is presentable. Re-resolve those independently
	// versioned children on every projection; the parent hash alone cannot
	// establish whether an image was acquired, replaced, damaged or repaired.
	if a.kind == "chapters" && a.role == "inline" {
		b, m, e := companionContentMode(ctx, d.roots, podcast, a.id, base, true, meta)
		if ctx.Err() != nil {
			return companionProof{}, ctx.Err()
		}
		if errors.Is(e, errMediaHeld) || errors.Is(e, errAcquisitionHeld) || errors.Is(e, sql.ErrNoRows) || errors.Is(e, errCover) {
			return companionProof{}, nil
		}
		if e != nil {
			return companionProof{}, e
		}
		return companionProof{allowed: true, mime: m, excerpt: string(b)}, nil
	}
	// Cached/background proof work never receives a credential-bearing base.
	base = d.origin + "/archive/" + podcast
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
	if len(a.inlineBody) != 0 && !a.file {
		// Exact plain text has no per-asset transformation or child links.
		// Share its proof only after comparing the actual bytes above.
		key.id = "plain-transcript"
	}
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
		c.noteBytes -= len(p.excerpt)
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
				_, p.mime, e = d.qualifyCompanionFile(work, v, nil, base)
			}
			if work.Err() != nil {
				return p, work.Err()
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
		if len(a.inlineBody) != 0 && !a.file {
			body, e := smallTranscript(work, a.inlineBody, "text/plain", true)
			p.allowed = e == nil && (&passthroughMetadata{ctx: work, meta: meta}).notesBounded(string(body), int(maxCompanionBytes))
			p.mime = "text/plain; charset=utf-8"
			return p, work.Err()
		}
		b, m, e := companionContentMode(work, d.roots, podcast, a.id, base, (a.kind == "notes" && a.role != "legacy") || (a.kind == "chapters" && a.role == "inline"), meta)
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
		if a.kind == "notes" || a.kind == "chapters" && a.role == "inline" {
			p.excerpt = string(b)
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
		for len(c.entries) >= rssCompanionProofLimit || c.noteBytes+len(p.excerpt) > rssNoteCacheBytes {
			last := c.order.Back()
			old := last.Value.(companionProof)
			delete(c.entries, old.key)
			c.noteBytes -= len(old.excerpt)
			c.order.Remove(last)
		}
		c.entries[key] = c.order.PushFront(p)
		c.noteBytes += len(p.excerpt)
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
	releaseMetadata, ok := retainMetadataIndex(meta)
	if !ok {
		d.mu.Lock()
		c.workers--
		d.mu.Unlock()
		d.proofDone.Done()
		return finish(zero, errRSSProofIncomplete)
	}
	go func() {
		defer releaseMetadata()
		defer d.proofDone.Done()
		defer func() { d.mu.Lock(); c.workers--; d.mu.Unlock() }()
		work, cancel := context.WithTimeout(d.ctx, 2*time.Minute)
		defer cancel()
		p, e := qualify(work)
		_, _ = finish(p, e)
	}()
	return zero, errRSSProofIncomplete
}

// A single episode can have many independent representations. Keep only the
// small presentation flags and IDs of exceptional historical fallbacks. Current
// rows are unique in the selection; if a fallback is itself a current row it
// will be considered in its own position, not emitted twice.
type companionRSSState struct {
	chapters, inlineChapters, artwork bool
	inlineRef                         companionRSSRef
	inlineProof                       companionProof
	notes                             map[string]bool
	fallbacks                         map[string]bool
}

func (d *rssDelivery) emitCompanionRSS(ctx context.Context, podcast, base, episode string, a companionRSSRef, state *companionRSSState, meta *PodcastMeta, contextKey string, emit func(companionRSSRef, companionProof) error) error {
	if a.kind == "notes" && state.notes[a.role] || a.kind == "chapters" && (a.role == "inline" && state.inlineChapters || a.role != "inline" && state.chapters) || a.kind == "artwork" && state.artwork {
		return nil
	}
	root := a.id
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
	if !p.allowed {
		return nil
	}
	if a.kind == "transcript" && a.id != root {
		if a.preferred || state.fallbacks[a.id] {
			return nil
		}
		if state.fallbacks == nil {
			state.fallbacks = map[string]bool{}
		}
		state.fallbacks[a.id] = true
	}
	if e = emit(a, p); e != nil {
		return e
	}
	switch a.kind {
	case "notes":
		if state.notes == nil {
			state.notes = map[string]bool{}
		}
		state.notes[a.role] = true
	case "chapters":
		if a.role == "inline" {
			state.inlineChapters = true
		} else {
			state.chapters = true
		}
	case "artwork":
		state.artwork = true
	}
	return nil
}

func companionRSSAsset(base string, a companionRSSRef, p companionProof, meta *PodcastMeta, ctx context.Context) rssAssetRef {
	lang := a.language
	if !validCompanionLanguage(lang) || !(&passthroughMetadata{ctx: ctx, meta: meta}).text(lang) {
		lang = ""
	}
	relation := ""
	if a.caption {
		relation = "captions"
	}
	return rssAssetRef{URL: base + "/asset/" + a.id, MIME: p.mime, Language: lang, Relation: relation}
}

// Resolve explicit show roles without selecting unrelated historical artwork.
// A previous version is not new-source authority until positively associated
// with that source generation.
func (d *rssDelivery) showArtwork(ctx context.Context, podcast, base string, meta *PodcastMeta, proofContext string) (map[string]string, int64, bool, error) {
	if d.roots.catalogue.version < 16 {
		return nil, 0, false, nil
	}
	type roleRef struct {
		role       string
		generation int64
		ref        companionRSSRef
	}
	var refs []roleRef
	c := d.roots.catalogue
	e := c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT k.role,r.last_generation,coalesce(a.asset_id,''),coalesce(a.sha256,''),`+companionFileFlag(c.version, "a")+` FROM (SELECT 'rss' AS role UNION ALL SELECT 'itunes') k JOIN show_artwork_roles r ON r.rowid=(SELECT x.rowid FROM show_artwork_roles x WHERE x.podcast_id=? AND x.role=k.role ORDER BY x.last_generation DESC LIMIT 1) LEFT JOIN companion_declarations d ON d.declaration_id=r.declaration_id LEFT JOIN companion_assets a ON a.asset_id=d.current_id AND a.podcast_id=r.podcast_id AND a.kind='artwork' AND a.episode_id IS NULL AND a.state='retained' AND `+companionIntegritySQL(c.version, "a")+` AND EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=d.declaration_id AND v.asset_id=a.asset_id AND v.source_generation=r.source_generation)`, podcast)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v roleRef
			v.ref.kind = "artwork"
			if e = rows.Scan(&v.role, &v.generation, &v.ref.id, &v.ref.hash, &v.ref.file); e != nil {
				return e
			}
			refs = append(refs, v)
		}
		return rows.Err()
	})
	if e != nil {
		return nil, 0, false, e
	}
	if len(refs) == 0 {
		return nil, 0, false, nil
	}
	if len(refs) != 2 {
		return nil, 0, true, errCatalogue
	}
	links := map[string]string{}
	var rssGeneration int64
	for _, v := range refs {
		if v.role == "rss" {
			rssGeneration = v.generation
		}
		if v.ref.id == "" {
			continue
		}
		proof, e := d.companionProof(ctx, podcast, base, v.ref, meta, proofContext)
		if e != nil {
			return nil, 0, true, e
		}
		if proof.allowed {
			links[v.role] = base + "/asset/" + v.ref.id
		}
	}
	return links, rssGeneration, true, nil
}
