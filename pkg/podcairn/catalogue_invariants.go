package podcairn

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"sync/atomic"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Read and write dependencies use SQLite's own compiled table/column
// identities, not string parsing or the mutation caller's claimed scope.
// An empty column denotes the whole table (including row membership).
type invariantColumns map[string]map[string]bool

func (d invariantColumns) add(table, column string) {
	if d[table] == nil {
		d[table] = make(map[string]bool)
	}
	d[table][column] = true
}

func (d invariantColumns) overlaps(other invariantColumns) bool {
	for table, columns := range d {
		changed := other[table]
		if len(changed) == 0 {
			continue
		}
		if columns[""] || changed[""] {
			return true
		}
		for column := range columns {
			if changed[column] {
				return true
			}
		}
	}
	return false
}

// A locality annotation belongs to the invariant itself, not the writer.
// Its anchor partitions every potentially violating row by one identity.
// Other dependencies without a provable key (e.g. intents in an archive
// predicate, or deletion journals in an episode predicate) select the full
// predicate instead. The full SQL is the same predicate without a filter.
type invariantDomain uint8

const (
	globalDomain invariantDomain = iota
	episodeDomain
	podcastDomain
	assetDomain
)

type catalogueInvariant struct {
	query              string
	domain             invariantDomain
	anchor             string
	rulePatterns       bool
	networkRules       bool
	notificationConfig bool
	since              int // first schema that has the table
}

func globalInvariant(query string) catalogueInvariant {
	return catalogueInvariant{query: query}
}
func episodeInvariant(query, anchor string) catalogueInvariant {
	return catalogueInvariant{query: query, domain: episodeDomain, anchor: anchor}
}
func podcastInvariant(query, anchor string) catalogueInvariant {
	return catalogueInvariant{query: query, domain: podcastDomain, anchor: anchor}
}

func assetInvariant(query, anchor string) catalogueInvariant {
	return catalogueInvariant{query: query, domain: assetDomain, anchor: anchor}
}

func acquisitionRuleInvariant() catalogueInvariant {
	return catalogueInvariant{query: `SELECT pattern FROM acquisition_rules WHERE /*affected*/ 1`, domain: podcastDomain, anchor: "podcast_id", rulePatterns: true}
}

// podcastSQL limits a check to everything that belongs to some podcasts.
func (c catalogueInvariant) podcastSQL(count int) string {
	scope := strings.TrimSuffix(strings.Repeat("?,", count), ",")
	switch c.domain {
	case episodeDomain:
		scope = "SELECT episode_id FROM episodes WHERE podcast_id IN (" + scope + ")"
	case assetDomain:
		scope = "SELECT asset_id FROM companion_assets WHERE podcast_id IN (" + scope + ")"
	}
	return strings.Replace(c.query, "/*affected*/", c.anchor+" IN ("+scope+") AND", 1)
}

type compiledCatalogueInvariant struct {
	catalogueInvariant
	reads invariantColumns
}

func (c catalogueInvariant) scopedSQL(count int) string {
	return strings.Replace(c.query, "/*affected*/", c.anchor+" IN ("+strings.TrimSuffix(strings.Repeat("?,", count), ",")+") AND", 1)
}

// Compile the actual invariant queries once against the independently defined
// canonical schema. EXPLAIN prepares the SELECT without scanning catalogue
// data. Publish only a complete successful plan, never a partial one.
var catalogueInvariantPlan atomic.Pointer[[]compiledCatalogueInvariant]

func compileCatalogueInvariants(ctx context.Context) ([]compiledCatalogueInvariant, error) {
	db, e := sql.Open("sqlite", ":memory:")
	if e != nil {
		return nil, e
	}
	defer db.Close()
	q, e := db.Conn(ctx)
	if e != nil {
		return nil, e
	}
	defer q.Close()
	if e = applyCatalogueSchema(ctx, q.ExecContext, catalogueVersion); e != nil {
		return nil, e
	}
	var reads invariantColumns
	var unknown bool
	e = q.Raw(func(raw any) error {
		a, ok := raw.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errCatalogue
		}
		return a.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, db, _ string) sqlite.AuthorizerReturnCode {
			switch action {
			case sqlite.AuthRead:
				if db != "main" || table == "" {
					unknown = true
				} else {
					reads.add(table, column)
				}
			case sqlite.AuthSelect, sqlite.AuthFunction, sqlite.AuthRecursive:
			default:
				unknown = true
			}
			return sqlite.AuthorizerOK
		})
	})
	if e != nil {
		return nil, e
	}
	var plan []compiledCatalogueInvariant
	for _, check := range catalogueInvariantQueries() {
		reads, unknown = make(invariantColumns), false
		rows, e := q.QueryContext(ctx, "EXPLAIN "+check.query)
		if e != nil {
			return nil, e
		}
		if e = rows.Close(); e != nil || unknown || len(reads) == 0 {
			return nil, errCatalogue
		}
		if check.domain != globalDomain && (strings.Count(check.query, "/*affected*/") != 1 || check.anchor == "") {
			return nil, errCatalogue
		}
		plan = append(plan, compiledCatalogueInvariant{check, reads})
	}
	return plan, nil
}

// Each ordinary checked write owns a new observer. If compilation or
// observation fails, or the statement can change schema/connection state,
// fall back to the complete invariant set. The startup/restore/transition
// paths use the full checker directly.
type catalogueMutation struct {
	plan    []compiledCatalogueInvariant
	changed invariantColumns
	full    bool
	wide    bool
	rows    int
	keys    map[string]*invariantRowKeys
	touched map[string]bool // tables with changed rows
}

func newCatalogueMutation(ctx context.Context) *catalogueMutation {
	plan := catalogueInvariantPlan.Load()
	if plan == nil {
		built, e := compileCatalogueInvariants(ctx)
		if e != nil || ctx.Err() != nil {
			return nil
		}
		catalogueInvariantPlan.CompareAndSwap(nil, &built)
		plan = catalogueInvariantPlan.Load()
	}
	return &catalogueMutation{plan: *plan, changed: make(invariantColumns), keys: make(map[string]*invariantRowKeys), touched: make(map[string]bool)}
}

func (m *catalogueMutation) statement(action sqlite.AuthorizerActionCode, table, column, db string) {
	if m.full {
		return
	}
	switch action {
	case sqlite.AuthRead, sqlite.AuthSelect, sqlite.AuthFunction, sqlite.AuthTransaction, sqlite.AuthSavepoint, sqlite.AuthRecursive:
		return
	case sqlite.AuthPragma:
		if table == "user_version" && column == "" {
			return
		}
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if db == "main" && table != "" {
			if action != sqlite.AuthUpdate {
				column = ""
			}
			m.changed.add(table, column)
			return
		}
	}
	m.full = true
}

// The pre-update hook also observes real row changes (including REPLACE's
// implicit deletes and FK/trigger actions). A row not explained by the
// statement observer, or any insertion/deletion, marks all its columns.
// Scope keys use only small identifier prefixes of known canonical tables;
// companion payloads and accepted-item bodies are never copied here.
func (m *catalogueMutation) row(data sqlite.SQLitePreUpdateData) {
	if m.full {
		return
	}
	if data.DatabaseName != "main" || data.TableName == "" {
		m.full = true
		return
	}
	if data.Op != sqlite3.SQLITE_UPDATE || data.Depth() > 0 || len(m.changed[data.TableName]) == 0 {
		m.changed.add(data.TableName, "")
	}
	m.touched[data.TableName] = true
	if m.wide && m.keys == nil {
		return
	}
	m.rows++
	if m.rows == maxInvariantRows+1 {
		m.widen()
	}
	m.observeKeys(data)
}

// A feed with a long history changes more rows than are worth naming one by
// one, usually all in one podcast. Keep only the podcasts from here on: every
// table with such a key also binds its episodes and assets to that podcast.
func (m *catalogueMutation) widen() {
	m.wide = true
	for _, k := range m.keys {
		k.episodes, k.assets = nil, nil
	}
}

func (m *catalogueMutation) validate(ctx context.Context, q catalogueQuery) error {
	if m.full || m.wide && m.keys == nil {
		return checkCatalogueInvariants(ctx, q)
	}
	if _, e := readCatalogueInvariantVersion(ctx, q); e != nil {
		return e
	}
	for _, check := range m.plan {
		if check.reads.overlaps(m.changed) {
			query, args := m.validationSQL(check)
			if e := checkCatalogueInvariant(ctx, q, check.catalogueInvariant, query, args...); e != nil {
				return e
			}
		}
	}
	return nil
}

// A finite observation budget is a performance choice, never a validity
// limit. Larger transactions check the podcasts they changed, and beyond that
// many podcasts the complete catalogue.
const maxInvariantRows = 64

type invariantRowKeys struct {
	episodes, podcasts, assets                   map[string]bool
	episodeUnknown, podcastUnknown, assetUnknown bool
}

// Positions refer to the validated canonical DDL. Keep each prefix free of
// large payload columns. A key not present in this table's row cannot be
// inferred from current foreign keys: the old owner may already be gone.
func invariantKeyPositions(table string) (episode, podcast int) {
	switch table {
	case "publisher_identity_links", "publisher_episode_projection":
		return 1, 0
	case "episodes", "capacity_revalidations", "audio_changes":
		return 0, 1
	case "companion_assets", "companion_declarations":
		return 3, 2
	case "observations":
		return -1, 1
	case "companion_versions", "companion_version_links":
		return -1, 2
	case "companion_overflow":
		return 1, 0
	case "companion_blob_repair_previews", "companion_file_repairs":
		return -1, 2
	case "companion_removals":
		return -1, 1
	case "companion_file_intents", "companion_intent_mimes", "companion_intent_audio":
		return -1, 0
	case "intents":
		return 1, -1
	case "path_claims":
		return 4, 0
	case "protected_originals", "protected_promotions", "archived_alternate_sources", "media_assessments", "media_findings", "media_receipts", "feed_absences", "delivery_copies", "publisher_item_facts":
		return 0, -1
	case "folder_claims":
		return -1, 2
	case "rss_grants", "acquisition_rules":
		return -1, 1
	case "feed_credentials", "publisher_show_origin", "publisher_relocation_hints", "publisher_deferrals", "publisher_deferral_witnesses", "podcasts", "accepted_items", "deletion_intents", "deletion_files", "artwork_evidence", "artwork_intents", "protected_deletion_dirs", "artwork_roles", "supplement_roles", "private_locators", "identity_overflow", "acknowledged_problems", "server_answers", "delivery_checks":
		return -1, 0
	default:
		return -1, -1
	}
}

// invariantAssetPosition is the companion asset identifier's position in
// tables that name exactly one asset, or -1.
func invariantAssetPosition(table string) int {
	switch table {
	case "companion_assets", "companion_file_observations", "companion_files", "companion_verifications", "wavpack_correction_proofs", "companion_representation_mimes", "companion_audio", "companion_removals":
		return 0
	case "companion_versions", "companion_version_links", "companion_blob_repair_previews", "companion_blob_repair_history", "companion_file_repairs", "companion_file_repair_history":
		return 1
	default:
		return -1
	}
}

func (m *catalogueMutation) observeKeys(data sqlite.SQLitePreUpdateData) {
	episode, podcast := invariantKeyPositions(data.TableName)
	asset := invariantAssetPosition(data.TableName)
	if m.wide {
		episode, asset = -1, -1
	}
	if episode < 0 && podcast < 0 && asset < 0 {
		return
	}
	k := m.keys[data.TableName]
	if k == nil {
		k = &invariantRowKeys{episodes: make(map[string]bool), podcasts: make(map[string]bool), assets: make(map[string]bool), episodeUnknown: episode < 0, podcastUnknown: podcast < 0, assetUnknown: asset < 0}
		m.keys[data.TableName] = k
	}
	count := max(episode, podcast, asset) + 1
	if data.Count() < count {
		k.episodeUnknown, k.podcastUnknown, k.assetUnknown = true, true, true
		return
	}
	capture := func(read func(...any) error) {
		v := make([]any, count)
		if read(v...) != nil {
			k.episodeUnknown, k.podcastUnknown, k.assetUnknown = true, true, true
			return
		}
		if episode >= 0 {
			if id, ok := v[episode].(string); ok && validRootBinding(id) {
				k.episodes[id] = true
			} else {
				k.episodeUnknown = true
			}
		}
		if podcast >= 0 {
			if id, ok := v[podcast].(string); ok && validRootBinding(id) {
				k.podcasts[id] = true
			} else {
				k.podcastUnknown = true
			}
		}
		if asset >= 0 {
			if id, ok := v[asset].(string); ok && validCompanionID(id) {
				k.assets[id] = true
			} else {
				k.assetUnknown = true
			}
		}
	}
	if data.Op != sqlite3.SQLITE_INSERT {
		capture(data.Old)
	}
	if data.Op != sqlite3.SQLITE_DELETE {
		capture(data.New)
	}
	if m.wide && len(k.podcasts) > maxInvariantRows {
		m.keys = nil
	}
}

func (m *catalogueMutation) validationSQL(check compiledCatalogueInvariant) (string, []any) {
	if check.domain == globalDomain || m.full || m.wide && m.keys == nil {
		return check.query, nil
	}
	ids := make(map[string]bool)
	for table, cols := range check.reads {
		if !(invariantColumns{table: cols}).overlaps(m.changed) {
			continue
		}
		k := m.keys[table]
		if k == nil || m.wide && k.podcastUnknown || !m.wide && (check.domain == episodeDomain && k.episodeUnknown || check.domain == podcastDomain && k.podcastUnknown || check.domain == assetDomain && k.assetUnknown) {
			return check.query, nil
		}
		keys := k.episodes
		if m.wide || check.domain == podcastDomain {
			keys = k.podcasts
		} else if check.domain == assetDomain {
			keys = k.assets
		}
		if len(keys) == 0 {
			return check.query, nil
		}
		for id := range keys {
			ids[id] = true
		}
	}
	if len(ids) == 0 || len(ids) > 2*maxInvariantRows {
		return check.query, nil
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	args := make([]any, len(ordered))
	for i, id := range ordered {
		args[i] = id
	}
	if m.wide {
		return check.podcastSQL(len(args)), args
	}
	return check.scopedSQL(len(args)), args
}
