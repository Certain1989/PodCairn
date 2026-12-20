package podcairn

import (
	"database/sql"
	"strings"
	"testing"
)

// Scope keys are read by position from pre-update rows; every declared
// position must name the identifier column it claims in the canonical schema.
func TestInvariantKeyPositionsMatchSchema(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	catMust(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	catMust(t, applyCatalogueSchema(ctx, db.ExecContext, catalogueVersion))
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	catMust(t, err)
	var tables []string
	for rows.Next() {
		var name string
		catMust(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	catMust(t, rows.Close())
	declared := 0
	for _, table := range tables {
		var columns []string
		info, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
		catMust(t, err)
		for info.Next() {
			var name string
			catMust(t, info.Scan(&name))
			columns = append(columns, name)
		}
		catMust(t, info.Close())
		episode, podcast := invariantKeyPositions(table)
		for _, key := range []struct {
			position int
			column   string
		}{{episode, "episode_id"}, {podcast, "podcast_id"}, {invariantAssetPosition(table), "asset_id"}} {
			if key.position < 0 {
				continue
			}
			declared++
			if key.position >= len(columns) || columns[key.position] != key.column {
				t.Errorf("%s position %d is not %s: %v", table, key.position, key.column, columns)
			}
		}
	}
	if declared == 0 {
		t.Fatal("no scope keys declared")
	}
}

// After a single ordinary companion write, every affected invariant is
// validated with a podcast, episode or asset scope rather than a full scan.
func TestSingleCompanionWriteUsesScopedInvariants(t *testing.T) {
	ctx := t.Context()
	plan, err := compileCatalogueInvariants(ctx)
	catMust(t, err)
	for _, table := range []string{"companion_assets", "companion_files", "companion_declarations", "companion_versions", "companion_version_links"} {
		episode, podcast := invariantKeyPositions(table)
		asset := invariantAssetPosition(table)
		m := &catalogueMutation{plan: plan, changed: make(invariantColumns), keys: map[string]*invariantRowKeys{
			table: {episodes: map[string]bool{}, podcasts: map[string]bool{}, assets: map[string]bool{}, episodeUnknown: episode < 0, podcastUnknown: podcast < 0, assetUnknown: asset < 0},
		}}
		m.changed.add(table, "")
		k := m.keys[table]
		if episode >= 0 {
			k.episodes[testEpisodeID] = true
		}
		if podcast >= 0 {
			k.podcasts[testPodcastID] = true
		}
		if asset >= 0 {
			k.assets[strings.Repeat("a", 64)] = true
		}
		for _, check := range plan {
			if !check.reads.overlaps(m.changed) {
				continue
			}
			if check.domain == globalDomain {
				// Global checks over companion tables would scan the whole archive per write.
				t.Errorf("%s insert runs a global invariant: %.120s", table, check.query)
				continue
			}
			query, args := m.validationSQL(check)
			if len(args) > 0 {
				continue
			}
			if check.domain == assetDomain && asset < 0 || check.domain == podcastDomain && podcast < 0 || check.domain == episodeDomain && episode < 0 {
				// This table cannot name the anchor; the complete query is the correct fallback.
				continue
			}
			t.Errorf("%s insert falls back to a full scan: %.120s", table, query)
		}
	}
}

// Scoped invariants omit cross-podcast comparisons that these composite
// foreign keys already make impossible, and rely on them to keep every
// joined row under the same podcast anchor. Direct SQL probes in
// TestScopedArchiveRelationships exercise the enforcement itself.
func TestInvariantScopeForeignKeys(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	catMust(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	catMust(t, applyCatalogueSchema(ctx, db.ExecContext, catalogueVersion))
	for _, fk := range []struct{ table, parent, from, to string }{
		{"companion_assets", "episodes", "podcast_id,episode_id", "podcast_id,episode_id"},
		{"companion_assets", "companion_assets", "podcast_id,parent_id,parent_scope,retained_state", "podcast_id,asset_id,role_scope,state"},
		{"companion_declarations", "episodes", "podcast_id,episode_id", "podcast_id,episode_id"},
		{"companion_declarations", "companion_assets", "podcast_id,parent_id,parent_scope,retained_state", "podcast_id,asset_id,role_scope,state"},
		{"companion_version_links", "companion_declarations", "podcast_id,declaration_id,role_scope,mime,language", "podcast_id,declaration_id,role_scope,mime,language"},
		{"companion_version_links", "companion_assets", "podcast_id,asset_id,role_scope,mime,language,retained_state", "podcast_id,asset_id,role_scope,mime,language,state"},
		{"companion_versions", "companion_version_links", "podcast_id,declaration_id,asset_id", "podcast_id,declaration_id,asset_id"},
		{"companion_overflow", "episodes", "podcast_id,episode_id", "podcast_id,episode_id"},
		{"companion_file_intents", "companion_declarations", "podcast_id,declaration_id", "podcast_id,declaration_id"},
		{"companion_blob_repair_previews", "companion_assets", "podcast_id,asset_id", "podcast_id,asset_id"},
		{"companion_file_repairs", "companion_assets", "podcast_id,asset_id", "podcast_id,asset_id"},
		{"deletion_files", "episodes", "podcast_id,episode_id", "podcast_id,episode_id"},
	} {
		rows, err := db.QueryContext(ctx, "SELECT id,\"table\",\"from\",\"to\" FROM pragma_foreign_key_list(?) ORDER BY id,seq", fk.table)
		catMust(t, err)
		from, to, parent := map[int][]string{}, map[int][]string{}, map[int]string{}
		for rows.Next() {
			var id int
			var p, f, c string
			catMust(t, rows.Scan(&id, &p, &f, &c))
			from[id], to[id], parent[id] = append(from[id], f), append(to[id], c), p
		}
		catMust(t, rows.Close())
		found := false
		for id := range from {
			if parent[id] == fk.parent && strings.Join(from[id], ",") == fk.from && strings.Join(to[id], ",") == fk.to {
				found = true
			}
		}
		if !found {
			t.Errorf("%s lacks foreign key (%s) -> %s(%s)", fk.table, fk.from, fk.parent, fk.to)
		}
	}
}
