package podcairn

import (
	"bytes"
	"compress/flate"
	"container/list"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type companionRSSRef struct {
	id, kind, language, hash, role string
	generation                     int64
	priority                       int
	preferred, damaged, file       bool
	caption                        bool
	artworkRoles                   int
	transcriptRoot                 string
	evidence                       companionFileEvidence
}

// Historical working-set size, retained as an evidence-cache sizing unit and
// regression-test threshold. It is not a limit on the delivered history.
const maxRSSCompanionRefs = 50000
const rssCompanionPageSize = 4096

// companionIntegritySQL is for the extras that the last verification found
// intact, if there was one.
func companionIntegritySQL(alias string) string {
	return companionStateSQL(alias, "!='verified'")
}

// deliverableCompanionSQL also takes those that it could not read. That says
// nothing about them, so whoever delivers them has to look, as always.
func deliverableCompanionSQL(alias string) string {
	return companionStateSQL(alias, "NOT IN ('verified','unreadable')")
}

// unreadCompanionSQL is for the extras that the last verification could not
// read. That they were complete when they were archived is not enough then.
func unreadCompanionSQL(alias string) string {
	return "EXISTS(SELECT 1 FROM companion_file_observations cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status='unreadable')"
}

func companionStateSQL(alias, unfit string) string {

	base := "NOT EXISTS(SELECT 1 FROM companion_verifications cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status!='verified')"

	base += " AND NOT EXISTS(SELECT 1 FROM companion_file_observations cv WHERE cv.asset_id=" + alias + ".asset_id AND cv.status " + unfit + ")"

	base += " AND NOT EXISTS(SELECT 1 FROM companion_file_repairs cr WHERE cr.asset_id=" + alias + ".asset_id AND cr.phase IN ('approved','cleanup'))"

	return base
}

// Resolve a role's latest explicit association, including absence. Join only
// its retained original with positive evidence in that source generation.
// This query fragment takes a bound podcast and normalized episode expression.
const artworkCurrentVersionSQL = `EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=d.declaration_id AND v.asset_id=a.asset_id AND v.source_generation=r.source_generation)`
const artworkPresentationGenerationSQL = `CASE WHEN a.asset_id=r.fallback_asset_id AND NOT ` + artworkCurrentVersionSQL + ` THEN r.fallback_generation ELSE r.last_generation END`

func currentArtworkJoin(podcast, episode string) string {
	return ` JOIN artwork_roles r ON r.rowid=(SELECT x.rowid FROM artwork_roles x WHERE x.podcast_id=` + podcast + ` AND x.episode_key=` + episode + ` AND x.role=k.role ORDER BY x.last_generation DESC LIMIT 1) LEFT JOIN companion_declarations d ON d.declaration_id=r.declaration_id LEFT JOIN companion_assets a ON a.asset_id=coalesce((SELECT ca.asset_id FROM companion_assets ca WHERE ca.asset_id=d.current_id AND ca.state='retained' AND ` + deliverableCompanionSQL("ca") + ` AND EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=d.declaration_id AND v.asset_id=ca.asset_id AND v.source_generation=r.source_generation)),r.fallback_asset_id) AND a.podcast_id=r.podcast_id AND a.kind='artwork' AND coalesce(a.episode_id,'')=r.episode_key AND a.state='retained' AND ` + deliverableCompanionSQL("a")
}

// One bounded catalogue pass, not one query per episode of an entire history.
// Tracked content versions are preferred only when a declaration still points
// at them. Untracked rows include inline notes/chapters and legacy evidence.
func preferredCompanionSQL(alias string) string {

	return `(` + alias + `.kind='notes' OR EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=` + alias + `.asset_id) OR NOT EXISTS(SELECT 1 FROM companion_version_links v WHERE v.asset_id=` + alias + `.asset_id))`
}

// Legacy rows have no source-role evidence; keep the prior description view only
// when no explicitly identified note role has been acquired.
func companionRoleSQL(alias string) string {
	return `CASE WHEN ` + alias + `.kind='chapters' AND ` + alias + `.storage_kind='inline' AND ` + alias + `.mime='application/vnd.podlove.simple-chapters+json' THEN 'inline' WHEN ` + alias + `.kind='chapters' THEN 'external' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,25)='inline:notes:description:' THEN 'description' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,21)='inline:notes:summary:' THEN 'summary' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,21)='inline:notes:encoded:' THEN 'encoded' WHEN ` + alias + `.kind='notes' AND substr(` + alias + `.locator,1,22)='inline:notes:metadata:' THEN 'metadata' ELSE 'legacy' END`
}

// A retained version can be shared by multiple declarations. Assert captions
// only when every current association explicitly has that role. Do not copy
// the current role onto an old historical fallback with no such association.
func captionDeclarationSQL(alias string) string {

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
func visitCompanionRSSRefs(ctx context.Context, c catalogueReader, podcast string, episodes []string, visit func([]companionRSSRow) error, only ...[]string) error {
	cursor := companionRSSRow{ordinal: -1}
	filter, scope := "", "e.podcast_id"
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
			// Seek the named episodes instead of walking the whole podcast.
			scope = "+e.podcast_id"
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

	assetSource += " INDEXED BY companion_current_order"

	// The role index permits an exact seek even when a missing role has
	// millions of obsolete versions. Older archives retain the same semantics
	// without requiring a schema change during offline observation.
	roleSource := assetSource
	historySource := "companion_assets n"

	roleSource = "companion_assets a INDEXED BY companion_role_order"
	historySource = "companion_assets n INDEXED BY companion_role_order"

	base := func(src string) string {
		return `SELECT a.asset_id FROM ` + src + ` WHERE a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind=k.kind AND a.state='retained' AND ` + deliverableCompanionSQL("a")
	}
	order := ` ORDER BY a.generation DESC,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END,a.asset_id LIMIT 1`
	selectOne := func(q string) string {
		single := `(` + q + order + `)`

		single = `coalesce((` + q + ` AND ` + preferredCompanionSQL("a") + order + `),` + single + `)`

		return single
	}
	roleBase := base(roleSource) + ` AND a.kind IN ('notes','chapters') AND ` + companionRoleSQL("a") + `=k.role AND (k.role!='legacy' OR NOT EXISTS(SELECT 1 FROM ` + historySource + ` WHERE n.podcast_id=?1 AND n.episode_id IS e.episode AND n.kind='notes' AND n.kind IN ('notes','chapters') AND ` + companionRoleSQL("n") + ` IN ('description','summary','encoded')))`
	single := `CASE WHEN k.kind IN ('notes','chapters') THEN ` + selectOne(roleBase) + ` ELSE ` + selectOne(base(assetSource)) + ` END`
	transcripts := preferredCompanionSQL("a")

	// Use the same keyset for selected single-valued and transcript rows. The
	// inner transcript predicate prevents rescanning an arbitrarily large
	// history prefix within one episode on every page.
	position := `(e.ordinal>?2 OR (e.ordinal=?2 AND coalesce(e.episode,'')>?3) OR (e.ordinal=?2 AND coalesce(e.episode,'')=?3 AND (a.generation<?4 OR (a.generation=?4 AND (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END>?5 OR (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END=?5 AND a.asset_id>?6))))))`
	// CROSS JOIN fixes the order: without it the planner walks every asset of
	// the whole archive and looks each one up in the few selected ones.
	query := `WITH eligible(episode,ordinal) AS MATERIALIZED (
 SELECT e.episode_id,e.ordinal FROM episodes e JOIN path_claims n ON n.podcast_id=?1 AND n.episode_id=e.episode_id AND n.reason='owned'
 WHERE ` + scope + `=?1 AND e.ordinal>=?2 AND ` + rssEpisodeSQL + filter + showSQL + `
), kinds(kind,role) AS (VALUES ('notes','description'),('notes','summary'),('notes','encoded'),('notes','legacy'),('notes','metadata'),('chapters','external'),('chapters','inline')), singles AS (
 SELECT e.episode,e.ordinal,` + single + ` AS id FROM eligible e CROSS JOIN kinds k
), selected AS (
 SELECT e.episode,e.ordinal,a.asset_id,0 AS artwork_roles FROM singles e JOIN companion_assets a ON a.asset_id=e.id WHERE ` + position + `
 UNION ALL SELECT e.episode,e.ordinal,a.asset_id,0 FROM eligible e CROSS JOIN ` + assetSource + ` ON a.podcast_id=?1 AND a.episode_id IS e.episode AND a.kind='transcript' AND a.state='retained' AND ` + transcripts + ` WHERE ` + position + `
 UNION ALL SELECT e.episode,e.ordinal,a.asset_id,sum(CASE k.role WHEN 'itunes' THEN 1 WHEN 'media' THEN 2 ELSE 4 END) FROM eligible e CROSS JOIN (SELECT 'itunes' AS role UNION ALL SELECT 'media' UNION ALL SELECT 'rss') k` + currentArtworkJoin("?1", "coalesce(e.episode,'')") + ` WHERE a.asset_id IS NOT NULL AND ` + position + ` GROUP BY e.episode,e.ordinal,a.asset_id
) SELECT coalesce(s.episode,'') AS episode,s.ordinal,a.asset_id,a.kind,a.language,a.sha256,` + companionRoleSQL("a") + `,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,` + preferredCompanionSQL("a") + `,NOT (` + deliverableCompanionSQL("a") + `),` + companionFileFlag("a") + `,coalesce(f.size,0),` + companionRepresentationSQL("a") + `,coalesce(a.effective,''),` + captionDeclarationSQL("a") + `,s.artwork_roles FROM selected s CROSS JOIN companion_assets a ON a.asset_id=s.asset_id LEFT JOIN companion_files f ON f.asset_id=a.asset_id` + selectedFilter + ` ORDER BY s.ordinal,episode,a.generation DESC,priority,a.asset_id LIMIT ` + strconv.Itoa(rssCompanionPageSize)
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
				if e = rows.Scan(&row.episode, &row.ordinal, &v.id, &v.kind, &v.language, &v.hash, &v.role, &v.generation, &v.priority, &v.preferred, &v.damaged, &v.file, &v.evidence.size, &v.evidence.representation, &v.evidence.effective, &v.caption, &v.artworkRoles); e != nil {
					return e
				}
				v.evidence.kind, v.evidence.hash, v.evidence.episode = v.kind, v.hash, row.episode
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
		if prev.kind == "notes" || prev.kind == "chapters" {
			source += " INDEXED BY companion_role_order"
		}
		base := `SELECT a.asset_id,a.kind,a.language,a.sha256,` + companionRoleSQL("a") + `,a.generation,CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END AS priority,` + preferredCompanionSQL("a") + `,` + companionFileFlag("a") + `,` + captionDeclarationSQL("a") + ` FROM ` + source + ` WHERE a.podcast_id=?1 AND a.episode_id IS ?2 AND a.kind=?3 AND a.state='retained' AND ` + deliverableCompanionSQL("a")
		keyset := ` AND (a.generation<?4 OR (a.generation=?4 AND (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END>?5 OR (CASE WHEN a.mime='text/html' THEN 0 ELSE 1 END=?5 AND a.asset_id>?6))))`
		order := ` ORDER BY a.generation DESC,priority,a.asset_id LIMIT 1`
		args := []any{podcast, dbText(episode), prev.kind, prev.generation, prev.priority, prev.id}
		seek := func(query string, params ...any) error {
			return q.QueryRowContext(ctx, query+order, params...).Scan(&v.id, &v.kind, &v.language, &v.hash, &v.role, &v.generation, &v.priority, &v.preferred, &v.file, &v.caption)
		}
		if prev.kind == "notes" || prev.kind == "chapters" {
			base += ` AND a.kind IN ('notes','chapters') AND ` + companionRoleSQL("a") + `=?7`
			args = append(args, prev.role)
			if prev.kind == "notes" {
				return seek(base+keyset, args...)
			}
			preferred := preferredCompanionSQL("a")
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

		if prev.kind == "transcript" {
			// All declarations sharing the same current content are considered. No
			// unrelated transcript is substituted for a failed representation.
			scope := ` AND a.asset_id!=?7 AND EXISTS(SELECT 1 FROM companion_version_links v JOIN companion_declarations d ON d.declaration_id=v.declaration_id WHERE d.current_id=?7 AND v.asset_id=a.asset_id)`
			if prev.id != prev.transcriptRoot {
				scope += keyset
			}
			e := seek(base+scope, append(args, prev.transcriptRoot)...)
			v.transcriptRoot = prev.transcriptRoot
			return e
		}
		preferred := preferredCompanionSQL("a")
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

// companionVersionPlace says whether a version is the one that its declaration
// names now, and whether it is the first of its role. If neither, a version
// before it was passed over, even if this is the first one selected.
func companionVersionPlace(ctx context.Context, c *catalogue, podcast, episode string, a companionRSSRef) (current, first bool, e error) {
	e = c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_declarations WHERE current_id=?)`, a.id).Scan(&current); e != nil || current {
			return e
		}
		role := ""
		args := []any{podcast, dbText(episode), a.kind, a.id, a.generation, a.priority}
		if a.kind == "notes" || a.kind == "chapters" {
			role = ` AND n.kind IN ('notes','chapters') AND ` + companionRoleSQL("n") + `=?7`
			args = append(args, a.role)
		}
		return q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM companion_assets n WHERE n.podcast_id=?1 AND n.episode_id IS ?2 AND n.kind=?3 AND n.state='retained'`+role+` AND n.asset_id!=?4 AND (n.generation>?5 OR n.generation=?5 AND (CASE WHEN n.mime='text/html' THEN 0 ELSE 1 END<?6 OR CASE WHEN n.mime='text/html' THEN 0 ELSE 1 END=?6 AND n.asset_id<?4) OR EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=n.asset_id)))`, args...).Scan(&first)
	})
	return current, first, e
}

type companionProofKey struct {
	id, hash, context string
	change            *rssChangeToken
}
type companionProof struct {
	key           companionProofKey
	allowed       bool
	unread        bool // nobody could look at it, so it is left out this time only
	mime, excerpt string
	packed        []byte // the excerpt while it is kept
	checked       time.Time
}

// Proofs with an excerpt and those without are dropped separately: many large
// notes must not make every picture be checked again.
type companionProofCache struct {
	entries      map[companionProofKey]*list.Element
	order, notes list.List
	busy         map[companionProofKey]bool
	workers      int
	noteBytes    int
}

// Complete qualified notes may be large. Bound the total cached note bytes, as
// they are kept (compressed), independently of the count of proofs; never
// truncate a delivered note. A feed is always read from its first note to its
// last, so it gains nothing from a cache that holds less than all of them.
const rssNoteCacheBytes = 32 << 20

func (p companionProof) pack() companionProof {
	if p.excerpt == "" {
		return p
	}
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.BestSpeed)
	_, e := io.WriteString(w, p.excerpt)
	if errors.Join(e, w.Close()) != nil {
		return p
	}
	p.excerpt, p.packed = "", bytes.Clone(b.Bytes())
	return p
}

func (p companionProof) unpack() (companionProof, error) {
	if p.packed == nil {
		return p, nil
	}
	b, e := io.ReadAll(flate.NewReader(bytes.NewReader(p.packed)))
	p.excerpt, p.packed = string(b), nil
	return p, e
}

func (p companionProof) noteBytes() int { return len(p.excerpt) + len(p.packed) }

func (c *companionProofCache) list(p companionProof) *list.List {
	if p.noteBytes() > 0 {
		return &c.notes
	}
	return &c.order
}

func (c *companionProofCache) remove(entry *list.Element) {
	p := entry.Value.(companionProof)
	delete(c.entries, p.key)
	c.noteBytes -= p.noteBytes()
	c.list(p).Remove(entry)
}

func (c *companionProofCache) keep(p companionProof, limit int) {
	if entry := c.entries[p.key]; entry != nil {
		c.remove(entry)
	}
	for c.notes.Len() > 0 && c.noteBytes+p.noteBytes() > rssNoteCacheBytes {
		c.remove(c.notes.Back())
	}
	for len(c.entries) >= limit {
		oldest := c.order.Back()
		if n := c.notes.Back(); oldest == nil || n != nil && n.Value.(companionProof).checked.Before(oldest.Value.(companionProof).checked) {
			oldest = n
		}
		if oldest == nil {
			break
		}
		c.remove(oldest)
	}
	c.entries[p.key] = c.list(p).PushFront(p)
	c.noteBytes += p.noteBytes()
}

// Bound evidence memory independently of companion body sizes. Eviction
// changes only proof work, not the catalogue selection or response size.
const rssCompanionProofLimit = 2 * maxRSSCompanionRefs

func (d *rssDelivery) inlineProofAsset(ctx context.Context, podcast string, ref companionRSSRef) (companionAsset, error) {
	var asset companionAsset
	e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		asset, e = readInlineCompanion(ctx, q, podcast, ref.id, ref.hash)
		return e
	})
	if e != nil {
		return companionAsset{}, e
	}
	return asset, nil
}

func invalidInlineProof(asset companionAsset, ref companionRSSRef) error {
	switch {
	case validInlineProof(asset, ref):
		return nil
	case asset.kind != "" && catalogueDigest(asset.body) != ref.hash:
		return errRSSDigestMismatch
	}
	return errMediaHeld
}

func validInlineProof(asset companionAsset, ref companionRSSRef) bool {
	return asset.kind == ref.kind && asset.hash == ref.hash && validInlineCompanionBody(asset) && (asset.kind != "notes" || validNoteScope(asset.locator, asset.effective, asset.hash))
}

// Read a small consecutive part of the selected RSS page on one checked
// connection. Keep no cursor, catalogue lock, or persistent body cache during
// digest verification or projection. A maximum-sized next body must fit in
// the byte budget; larger notes reduce the batch rather than being truncated.
const rssInlineProofBatch = 32
const rssInlineProofBatchBytes = 16 << 20

// The RSS assembly caller holds podcast exclusion across selection and projection.
func (d *rssDelivery) visitInlineProofInputs(ctx context.Context, podcast string, page []companionRSSRow, visit func(companionRSSRow, *companionAsset) error) error {
	for len(page) > 0 {
		if e := ctx.Err(); e != nil {
			return e
		}
		chunk := page[:min(len(page), rssInlineProofBatch)]
		var assets [rssInlineProofBatch]companionAsset
		count := len(chunk)
		// Avoid another checked connection when the chunk has only file-backed
		// or already unqualified references.
		hasInline := false
		for _, row := range chunk {
			if !row.ref.file && !row.ref.damaged {
				hasInline = true
				break
			}
		}
		if hasInline {
			e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
				stmt, e := q.PrepareContext(ctx, inlineCompanionQuery())
				if e != nil {
					return e
				}
				defer stmt.Close()
				var size int64
				for i, row := range chunk {
					if row.ref.file || row.ref.damaged {
						continue
					}
					if size > 0 && size+maxCompanionBytes > rssInlineProofBatchBytes {
						count = i
						break
					}
					a, e := scanInlineCompanion(stmt.QueryRowContext(ctx, row.ref.id, podcast, maxInlineCompanionBytes, row.ref.hash))
					if errors.Is(e, sql.ErrNoRows) {
						continue
					}
					if e != nil {
						return e
					}
					assets[i] = a
					size += int64(len(a.body))
				}
				return nil
			})
			if e != nil {
				return e
			}
		}
		for i, row := range chunk[:count] {
			var input *companionAsset
			if !row.ref.file && !row.ref.damaged {
				input = &assets[i]
			}
			if e := visit(row, input); e != nil {
				return e
			}
			assets[i] = companionAsset{}
		}
		page = page[count:]
	}
	return nil
}

// companionProof reports whether an extra is listed in a feed. One whose file
// goes on changing is left out this time.
func (d *rssDelivery) companionProof(ctx context.Context, podcast, base string, a companionRSSRef, meta *PodcastMeta, contextKey string, input *companionAsset) (companionProof, error) {
	p, e := startingAgain(func() (companionProof, error) {
		return d.companionProofOnce(ctx, podcast, base, a, meta, contextKey, input)
	})
	if errors.Is(e, errInspectionUncertain) && ctx.Err() == nil && d.ctx.Err() == nil {
		p, e = companionProof{unread: true}, nil
	}
	if e == nil && p.unread {
		leftOutNow(ctx)
	}
	return p, e
}

func (d *rssDelivery) companionProofOnce(ctx context.Context, podcast, base string, a companionRSSRef, meta *PodcastMeta, contextKey string, input *companionAsset) (companionProof, error) {
	physicalKey := ""
	var inline companionAsset
	if !a.file {
		if input != nil {
			inline = *input
		} else {
			var e error
			inline, e = d.inlineProofAsset(ctx, podcast, a)
			if errors.Is(e, sql.ErrNoRows) {
				return companionProof{}, nil
			}
			if e != nil {
				return companionProof{}, e
			}
		}
		if e := invalidInlineProof(inline, a); e != nil {
			d.noteWithheld(podcast, a.kind, a.role, e)
			return companionProof{}, nil
		}
		if a.kind == "notes" {
			// Relative links are qualified under the retained base, never the
			// consumer URL or a later publisher response URI.
			physicalKey = inline.locator
		}
	}
	// Inline chapter XML contains child artwork links, unlike a proof that
	// a parent document is presentable. Re-resolve those independently
	// versioned children on every projection; the parent hash alone cannot
	// establish whether an image was acquired, replaced, damaged or repaired.
	if a.kind == "chapters" && a.role == "inline" {
		b, m, e := projectSmallCompanion(ctx, d, podcast, a.id, base, true, inline, *meta)
		if ctx.Err() != nil {
			return companionProof{}, ctx.Err()
		}
		if refused(e) && !errors.Is(e, sql.ErrNoRows) {
			d.noteWithheld(podcast, a.kind, a.role, e)
		}
		if refused(e) || unseen(e) {
			return companionProof{unread: unseen(e)}, nil
		}
		if e != nil {
			return companionProof{}, e
		}
		return companionProof{allowed: true, mime: m, excerpt: string(b)}, nil
	}
	// Cached/background proof work never receives a credential-bearing base.
	base = d.origin + "/archive/" + podcast
	checks := feedChecksOf(ctx)
	picture := a.file && pictureKind(a.kind)
	facts, listed := pictureFacts, companionProof{allowed: true, mime: "image/jpeg"}
	if !picture {
		facts, listed.mime = checks.textFacts(a, a.evidence.representation, a.evidence.size), deliveredTextMIME(a.kind, a.evidence.representation)
	}
	if a.file && checks.unopenedExtra(ctx, a.id, a.hash, facts) {
		return listed, nil
	}
	start, trusted := time.Now(), false
	var current companionFilePresentation
	if a.file {
		var e error
		// Feed assembly holds this podcast's exclusion for the entire
		// selection and projection. The selected page contains live evidence;
		// other callers and historical fallbacks still query by asset ID.
		if a.evidence.size > 0 {
			current, e = d.openCompanionFileEvidence(ctx, d.roots, podcast, a.id, *meta, a.evidence)
		} else {
			current, e = d.openCompanionFilePresentation(ctx, d.roots, podcast, a.id, meta)
		}
		if unseen(e) && ctx.Err() == nil && d.ctx.Err() == nil {
			// Only this extra is left out, and only this time. That it can't be
			// looked at says nothing about it, so its result stays.
			return companionProof{unread: true}, nil
		}
		if refused(e) {
			// Whoever found something wrong with the file has ended its results.
			if !errors.Is(e, sql.ErrNoRows) {
				d.noteWithheld(podcast, a.kind, a.role, e)
			}
			return companionProof{}, nil
		}
		if e != nil {
			return companionProof{}, e
		}
		physicalKey = current.key
		defer current.f.close()
		if !picture {
			facts, listed.mime = checks.textFacts(a, current.representation, current.f.size), deliveredTextMIME(a.kind, current.representation)
		}
		stamp := checks.extraStamp(a.id, a.hash, facts)
		var now string
		if trusted, now, e = d.trustState(current.f, a.hash, stamp); e != nil {
			return companionProof{}, d.settled(current.f, e)
		}
		if trusted {
			checks.looked(a.id, stamp, start, current.f)
		} else {
			checks.rejectStamp(a.id, now, current.f)
		}
	}
	key := companionProofKey{id: a.id, hash: a.hash, context: contextKey + "\x00" + physicalKey}
	if a.file {
		key.change = current.f.change
	}

	zero := companionProof{key: key}
	stopped := ctx.Err()
	if a.file {
		stopped = d.settled(current.f, stopped)
	}
	if stopped != nil {
		return zero, stopped
	}
	if trusted && !picture {
		return listed, nil
	}
	d.mu.Lock()
	c := &d.companionProofs
	if c.entries == nil {
		c.entries = map[companionProofKey]*list.Element{}
		c.busy = map[companionProofKey]bool{}
	}
	if entry := c.entries[key]; entry != nil {
		p := entry.Value.(companionProof)
		// Check it once more to store the result while private RSS is on.
		unstored := a.file && p.allowed && checks != nil && facts != "" && fileStamp(current.stat) != "" && checks.stamp(a.id, a.hash, facts) == ""
		if p.allowed && !unstored || !p.allowed && time.Since(p.checked) < time.Minute {
			c.list(p).MoveToFront(entry)
			d.mu.Unlock()
			return p.unpack()
		}
		c.remove(entry)
	}
	if c.busy[key] {
		d.mu.Unlock()
		return zero, errRSSProofIncomplete
	}
	c.busy[key] = true
	d.mu.Unlock()
	busy, handedOver := true, false
	release := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if busy {
			delete(c.busy, key)
			busy = false
		}
	}
	defer func() {
		if !handedOver {
			release()
		}
	}()
	var withheld error
	unread := false // left out this time only, so nothing is remembered
	qualify := func(work context.Context, foreground bool, asset companionAsset) (companionProof, error) {
		p := zero
		if a.file {
			v := current
			var e error
			if !foreground {
				// The request may have released its podcast lock. Reopen
				// against current catalogue and physical evidence.
				v, e = d.openCompanionFilePresentation(work, d.roots, podcast, a.id, meta)
				if e == nil {
					defer v.f.close()
				}
			}
			if e == nil {
				if v.f.change != key.change || v.key != physicalKey || v.hash != a.hash || v.representation != current.representation || v.episode != current.episode || v.effective != current.effective {
					return p, errRSSProofIncomplete
				}
				if facts != "" && !picture {
					v.meta.compared = &comparedText{}
				}
				_, p.mime, e = d.qualifyCompanionFile(work, v, io.Discard, base)
			}
			if work.Err() != nil {
				return p, work.Err()
			}
			if refused(e) {
				withheld = e
				return p, nil
			}
			if unseen(e) && d.ctx.Err() == nil {
				unread = true
				return p, nil
			}
			if e != nil {
				return p, e
			}
			p.allowed = true
			if picture {
				feedChecksOf(work).keepPicture(a.id, a.hash, fileStamp(v.stat), v.f)
			} else if p.mime == listed.mime {
				feedChecksOf(work).keepText(a.id, a.hash, facts, fileStamp(v.stat), v.meta.compared, v.f)
			}
			return p, nil
		}

		// The foreground already read and validated the complete projection
		// input under the request's podcast exclusion. A background retry
		// must read it afresh; never retain the foreground body in its closure.
		var e error
		if !foreground {
			asset, e = d.inlineProofAsset(work, podcast, a)
			if e == nil {
				if withheld = invalidInlineProof(asset, a); withheld != nil {
					return p, nil
				}
			}
			if e == nil && a.kind == "notes" && asset.locator != physicalKey {
				return p, errRSSProofIncomplete
			}
		}
		var b []byte
		var m string
		if e == nil {
			project := func() (e error) {
				b, m, e = projectSmallCompanion(work, d, podcast, a.id, base, (a.kind == "notes" && a.role != "legacy") || (a.kind == "chapters" && a.role == "inline"), asset, *meta)
				return e
			}
			if pictureKind(a.kind) {
				m = "image/jpeg"
				e = checkPicture(work, pictureServable, a.hash, errCover, project)
			} else {
				e = project()
			}
		}
		if work.Err() != nil {
			return p, work.Err()
		}
		if refused(e) {
			withheld = e
			return p, nil
		}
		if unseen(e) {
			unread = true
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
		if a.file {
			if e := d.settled(current.f, nil); e != nil {
				release()
				return zero, e
			}
		}
		kept := p.pack()
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(c.busy, key)
		busy = false
		if e != nil {
			return zero, e
		}
		if unread {
			return companionProof{key: key, unread: true}, nil
		}
		if !p.allowed && withheld != nil && !errors.Is(withheld, sql.ErrNoRows) {
			d.noteWithheld(podcast, a.kind, a.role, withheld)
		}
		kept.checked = time.Now()
		c.keep(kept, min(rssCompanionProofLimit, d.budgets.effective().RSSCacheEntries))
		return p, nil
	}
	p, e := qualify(ctx, true, inline)
	if !errors.Is(e, context.DeadlineExceeded) {
		return finish(p, e)
	}
	// A pathological large transcript/image must not start from zero forever.
	if d.ctx.Err() != nil {
		return finish(zero, d.ctx.Err())
	}
	d.mu.Lock()
	if d.stopping || c.workers+d.proofWorkers >= d.proofWorkerLimit {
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
	handedOver = true
	go func() {
		defer releaseMetadata()
		defer d.proofDone.Done()
		defer func() { d.mu.Lock(); c.workers--; d.mu.Unlock() }()
		defer release()
		var fault error
		defer contained("extra", errRSSProofIncomplete, &fault)
		work, cancel := context.WithTimeout(withResultsOf(d.ctx, ctx), 2*time.Minute)
		defer cancel()
		p, e := qualify(work, false, companionAsset{})
		_, _ = finish(p, e)
	}()
	return zero, errRSSProofIncomplete
}

// A single episode can have many independent representations. Keep only the
// small presentation flags and IDs of exceptional historical fallbacks. Current
// rows are unique in the selection; if a fallback is itself a current row it
// will be considered in its own position, not emitted twice.
type companionRSSState struct {
	chapters, inlineChapters bool
	inlineRef                companionRSSRef
	inlineProof              companionProof
	notes                    map[string]bool
	fallbacks                map[string]bool
}

func (d *rssDelivery) emitCompanionRSS(ctx context.Context, podcast, base, episode string, a companionRSSRef, state *companionRSSState, meta *PodcastMeta, contextKey string, input *companionAsset, emit func(companionRSSRef, companionProof) error) error {
	if a.kind == "notes" && state.notes[a.role] || a.kind == "chapters" && (a.role == "inline" && state.inlineChapters || a.role != "inline" && state.chapters) {
		return nil
	}
	root := a.id
	var p companionProof
	var e error
	if !a.damaged {
		p, e = d.companionProof(ctx, podcast, base, a, meta, contextKey, input)
		if e != nil {
			return e
		}
	}
	// An older version takes the place of the current one only if that is unfit
	// or damaged. Among the older ones, one that can't be read now is passed over.
	for !p.allowed && a.kind != "artwork" {
		if p.unread {
			current, first, e := companionVersionPlace(ctx, d.roots.catalogue, podcast, episode, a)
			if e != nil {
				return e
			}
			if current || a.id == root && first {
				break
			}
		}
		a, e = nextCompanionRSSRef(ctx, d.roots.catalogue, podcast, episode, a)
		if errors.Is(e, sql.ErrNoRows) {
			break
		}
		if e != nil {
			return e
		}
		p, e = d.companionProof(ctx, podcast, base, a, meta, contextKey, nil)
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

	type roleRef struct {
		role       string
		generation int64
		ref        companionRSSRef
	}
	var refs []roleRef
	c := d.roots.catalogue
	e := c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT k.role,`+artworkPresentationGenerationSQL+`,coalesce(a.asset_id,''),coalesce(a.sha256,''),`+companionFileFlag("a")+` FROM (SELECT 'rss' AS role UNION ALL SELECT 'itunes' UNION ALL SELECT 'media') k`+currentArtworkJoin("?", "''"), podcast)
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
	if len(refs) != 3 {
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
		proof, e := d.companionProof(ctx, podcast, base, v.ref, meta, proofContext, nil)
		if e != nil {
			return nil, 0, true, e
		}
		if proof.allowed {
			links[v.role] = base + "/asset/" + v.ref.id
		}
	}
	return links, rssGeneration, true, nil
}

// noteWithheld says once a day per podcast and kind of item that the private
// feed leaves something out, and why. No publisher text is logged.
func (d *rssDelivery) noteWithheld(podcast, kind, role string, e error) {
	reason, action := failureReason(e), "inspect the companion files on the episode page"
	switch {
	case errors.Is(e, unix.ENOENT):
		reason = "file-missing"
	case errors.Is(e, errRSSDigestMismatch) || errors.Is(e, errRSSSizeMismatch):
		reason = "file-mismatch"
	}
	switch kind {
	case "notes":
		kind, reason, action = "show notes", "contain a private address or value of this podcast's feed, or cannot be read", "the original stays archived; see it on the episode page"
		if role == "metadata" {
			kind = "additional publisher metadata"
		}
	case "chapters", "transcript":
		if errors.Is(e, errMediaHeld) {
			reason, action = "contains a private address or value of this podcast's feed, or cannot be read", "the original stays archived; see it on the episode page"
		}
	}
	if d.limiter.logDue(podcast+"/"+kind, 24*time.Hour) {
		slog.Warn("item left out of the private feed", "podcast", publicID(podcast), "item", kind, "reason", reason, "action", action)
	}
}
