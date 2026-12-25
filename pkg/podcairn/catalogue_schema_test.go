package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCatalogueSchemaRegistry(t *testing.T) {
	const want = "00c1f7fdc0d34de72cf29735cb4855f76d7d30ef7e43a1766685e3cb9c630385"
	ctx := t.Context()
	// A released schema never changes: archives of 2.0.0-beta.3, -beta.4 and
	// -beta.5 have these.
	for version, digest := range map[int]string{
		36: "f1d28496af153a51fe476869dcd479525f40e21359f1ff219d523b666721a22d",
		37: "12ab188f02e7dcb225ced2002fa823263b04970f350b8b34063d497a208beb7e",
	} {
		if got, err := buildExpectedSchemaDigest(ctx, version); err != nil || got != digest {
			t.Fatalf("released schema %d changed: %s %v", version, got, err)
		}
	}
	got, err := buildExpectedSchemaDigest(ctx, catalogueVersion)
	catMust(t, err)
	if got != want {
		t.Fatalf("canonical schema identity changed: %s", got)
	}
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		got, err := schemaDigest(ctx, q)
		if err != nil || got != want {
			t.Fatalf("initialized schema differs: %s %v", got, err)
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	for _, version := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, catalogueVersion + 1} {
		if _, err := buildExpectedSchemaDigest(ctx, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported schema %d: %v", version, err)
		}
		if err := applyCatalogueSchema(ctx, nil, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported initialization %d: %v", version, err)
		}
		if _, err := catalogueUpgradeBackupName(version, version+1); !errors.Is(err, errUpgradeSchema) {
			t.Fatalf("invalid upgrade source %d: %v", version, err)
		}
	}
	name, err := catalogueUpgradeBackupName(catalogueVersion, catalogueVersion+1)
	catMust(t, err)
	if name != fmt.Sprintf("catalogue-v%d-to-v%d", catalogueVersion, catalogueVersion+1) {
		t.Fatal(name)
	}
}

func TestAcquisitionPolicySQLConstraints(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// Exercise the actual SQL constraints, not only management validation.
	const rule = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO acquisition_rules VALUES(?,?,0,'synthetic')`, rule, testPodcastID)
		return e
	}))
	for _, probe := range []struct{ name, statement string }{
		{"retired with active policy", `UPDATE podcasts SET retired=1`},
		{"invalid metadata boolean", `UPDATE podcasts SET strict_metadata=2`},
		{"invalid download cutoff", `UPDATE podcasts SET download_after=1`},
		{"duplicate rule position", `INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','00000000000000000000000000000001',0,'duplicate position')`},
		{"position outside limit", `INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','00000000000000000000000000000001',32,'out of bounds')`},
		{"foreign podcast", `INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','ffffffffffffffffffffffffffffffff',0,'orphan')`},
		{"malformed rule ID", `INSERT INTO acquisition_rules VALUES('invalid','00000000000000000000000000000001',1,'invalid identifier')`},
		{"empty rule pattern", `UPDATE acquisition_rules SET pattern=''`},
	} {
		catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
			tx, e := conn.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if _, e = tx.ExecContext(ctx, probe.statement); e == nil {
				t.Errorf("SQL accepted %s", probe.name)
			}
			return nil
		}))
	}
	catalogueCount(t, r.catalogue, "acquisition_rules", 1)
}

func TestScopedArchiveRelationships(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	labelFixtureArchives(t, r.catalogue, 3, 3)
	other := fmt.Sprintf("%032x", 3)
	const asset = `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256,storage_kind) VALUES(?1,?2,?3,?4,'https://example.invalid/art',CASE WHEN ?4='chapters' THEN 'application/json+chapters' ELSE 'image/png' END,'',?5,0,0,?6,?7,?8,CASE WHEN ?6='retained' THEN 'file' ELSE 'none' END)`
	const declaration = `INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,current_id) VALUES(?1,'f'||substr(?1,2),?,?,?,'https://example.invalid/art','image/png','',?,0,0,?)`
	id := func(n int) string { return fmt.Sprintf("%064x", n) }
	hash := catalogueDigest([]byte("synthetic"))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		tx, e := q.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		// Valid same-archive and show-level references remain admissible.
		for _, args := range [][]any{{id(1), testPodcastID, testEpisodeID, "chapters", nil, "retained", nil, hash}, {id(2), testPodcastID, nil, "artwork", nil, "retained", nil, hash}, {id(3), other, nil, "artwork", nil, "pending", nil, nil}, {id(4), testPodcastID, testEpisodeID, "chapter-art", id(1), "pending", nil, nil}} {
			if _, e = tx.Exec(asset, args...); e != nil {
				return e
			}
		}
		for _, n := range []int{1, 2} {
			if _, e = tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,9)`, id(n)); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(declaration, id(5), testPodcastID, nil, "artwork", nil, id(2)); e != nil {
			return e
		}
		// Chapter art may be pending, but its parent must be an actual
		// retained chapter document in the same scope.
		if _, e = tx.Exec(declaration, id(13), testPodcastID, testEpisodeID, "chapter-art", id(1), nil); e != nil {
			return e
		}
		for _, args := range [][]any{{id(14), testPodcastID, testEpisodeID, "chapters", nil, "retained", nil, hash}, {id(15), testPodcastID, testEpisodeID, "chapter-art", id(14), "retained", nil, hash}, {id(16), testPodcastID, testEpisodeID, "chapters", nil, "pending", nil, nil}} {
			if _, e = tx.Exec(asset, args...); e != nil {
				return e
			}
		}
		for _, n := range []int{14, 15} {
			if _, e = tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,9)`, id(n)); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(declaration, id(17), testPodcastID, testEpisodeID, "chapter-art", id(14), id(15)); e != nil {
			return e
		}
		for _, pair := range [][2]string{{id(5), id(2)}, {id(17), id(15)}} {
			if e = recordCompanionObservation(ctx, tx, testPodcastID, pair[0], pair[1], "https://example.invalid/art", 0, 0); e != nil {
				return e
			}
		}
		// A same-scope retained asset can only become current after an
		// explicit association; the deferred FK permits atomic import.
		if _, e = tx.Exec(asset, id(26), testPodcastID, nil, "artwork", nil, "retained", nil, hash); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,9)`, id(26)); e != nil {
			return e
		}
		// Independently exercise the genuine inline representation boundary.
		if _, e = tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,'notes','inline:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id(28), testPodcastID, []byte("synthetic"), hash); e != nil {
			return e
		}
		foreignKeys := func(want int) {
			t.Helper()
			var n int
			catMust(t, tx.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&n))
			if n != want {
				t.Fatalf("foreign key violations: got %d want %d", n, want)
			}
		}
		foreignKeys(0)
		_, e = tx.Exec(`UPDATE companion_declarations SET current_id=? WHERE declaration_id=?`, id(26), id(5))
		catMust(t, e)
		foreignKeys(1)
		catMust(t, recordCompanionObservation(ctx, tx, testPodcastID, id(5), id(26), "https://example.invalid/new", 0, 0))
		foreignKeys(0)
		// File-backed bytes are absent from the catalogue, not an empty BLOB.
		_, e = tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,'artwork','https://example.invalid/file','image/png','',0,0,'retained','file',?)`, id(27), testPodcastID, hash)
		catMust(t, e)
		foreignKeys(1)
		_, e = tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, id(27), len("synthetic"))
		catMust(t, e)
		foreignKeys(0)
		_, e = tx.Exec(`UPDATE companion_declarations SET current_id=? WHERE declaration_id=?`, id(2), id(5))
		catMust(t, e)
		_, e = tx.Exec(`UPDATE companion_assets SET mime='image/jpeg' WHERE asset_id=?`, id(26))
		if e == nil {
			t.Fatal("associated historical representation could be mutated")
		}
		for _, probe := range []struct {
			name, sql string
			args      []any
		}{
			{"zero file size", `UPDATE companion_files SET size=0 WHERE asset_id=?`, []any{id(27)}},
			{"size beyond the structural ceiling", `UPDATE companion_files SET size=1099511627777 WHERE asset_id=?`, []any{id(27)}},
			{"file with empty BLOB sentinel", `UPDATE companion_assets SET body=x'' WHERE asset_id=?`, []any{id(27)}},
			{"inline with absent bytes", `UPDATE companion_assets SET body=NULL WHERE asset_id=?`, []any{id(28)}},
			{"file claim on inline asset", `INSERT INTO companion_files(asset_id,size) VALUES(?,10485761)`, []any{id(28)}},
			{"unretained storage kind", `UPDATE companion_assets SET storage_kind='inline' WHERE asset_id=?`, []any{id(4)}},
			{"wrong retained membership scope", `INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,?,podcast_id,role_scope,mime,language FROM companion_declarations WHERE declaration_id=?`, []any{id(1), id(5)}},
			{"pending membership", `INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,?,podcast_id,role_scope,mime,language FROM companion_declarations WHERE declaration_id=?`, []any{id(4), id(13)}},
			{"observation without membership", `INSERT INTO companion_versions VALUES(?,?,?,0,'https://example.invalid/art',0,0)`, []any{id(13), id(15), testPodcastID}},
			{"foreign observation scope", `INSERT INTO companion_versions VALUES(?,?,?,0,'https://example.invalid/other',0,0)`, []any{id(5), id(2), other}},
			{"empty observation locator", `INSERT INTO companion_versions VALUES(?,?,?,0,'',0,0)`, []any{id(5), id(2), testPodcastID}},
			{"foreign episode", asset, []any{id(6), other, testEpisodeID, "artwork", nil, "pending", nil, nil}},
			{"recognition used as identity", `UPDATE companion_declarations SET recognition_key=declaration_id WHERE declaration_id=?`, []any{id(5)}},
			{"malformed recognition key", `UPDATE companion_declarations SET recognition_key='invalid' WHERE declaration_id=?`, []any{id(5)}},
			{"duplicate recognition key", `UPDATE companion_declarations SET recognition_key=(SELECT recognition_key FROM companion_declarations WHERE declaration_id=?) WHERE declaration_id=?`, []any{id(5), id(13)}},
			{"standalone recognition used as identity", `UPDATE companion_assets SET recognition_key=asset_id WHERE asset_id=?`, []any{id(1)}},
			{"foreign parent", asset, []any{id(7), other, nil, "chapter-art", id(1), "pending", nil, nil}},
			{"show child of episode chapter", asset, []any{id(18), testPodcastID, nil, "chapter-art", id(1), "pending", nil, nil}},
			{"artwork parent", asset, []any{id(19), testPodcastID, nil, "chapter-art", id(2), "pending", nil, nil}},
			{"pending parent", asset, []any{id(20), testPodcastID, testEpisodeID, "chapter-art", id(16), "pending", nil, nil}},
			{"show declaration for episode parent", declaration, []any{id(21), testPodcastID, nil, "chapter-art", id(1), nil}},
			{"episode declaration for show asset", declaration, []any{id(22), testPodcastID, testEpisodeID, "artwork", nil, id(2)}},
			{"wrong current kind", declaration, []any{id(23), testPodcastID, testEpisodeID, "artwork", nil, id(1)}},
			{"pending current", declaration, []any{id(24), testPodcastID, testEpisodeID, "chapter-art", id(1), id(4)}},
			{"wrong current parent", declaration, []any{id(25), testPodcastID, testEpisodeID, "chapter-art", id(1), id(15)}},
			{"reverse parent kind mutation", `UPDATE companion_assets SET kind='artwork' WHERE asset_id=?`, []any{id(1)}},
			{"reverse parent scope mutation", `UPDATE companion_assets SET episode_id=NULL WHERE asset_id=?`, []any{id(1)}},
			{"reverse retained state mutation", `UPDATE companion_assets SET state='pending',body=NULL,sha256=NULL,storage_kind='none' WHERE asset_id=?`, []any{id(1)}},
			{"reverse current scope mutation", `UPDATE companion_assets SET episode_id=? WHERE asset_id=?`, []any{testEpisodeID, id(2)}},
			{"null retained digest", asset, []any{id(8), testPodcastID, testEpisodeID, "artwork", nil, "retained", nil, nil}},
			{"nonhex retained digest", asset, []any{id(9), testPodcastID, testEpisodeID, "artwork", nil, "retained", nil, fmt.Sprintf("%064s", "g")}},
			{"foreign current asset", declaration, []any{id(10), other, nil, "artwork", nil, id(2)}},
			{"foreign declaration episode", declaration, []any{id(11), other, testEpisodeID, "artwork", nil, nil}},
			{"foreign declaration parent", declaration, []any{id(12), other, nil, "chapter-art", id(1), nil}},
			{"foreign show artwork role", `INSERT INTO artwork_roles(podcast_id,episode_key,role,source_generation,role_key,declaration_id,first_generation,last_generation) VALUES(?,'','rss',0,?,?,0,0)`, []any{other, id(5), id(5)}},
			{"show declaration for episode artwork role", `INSERT INTO artwork_roles(podcast_id,episode_key,role,source_generation,role_key,declaration_id,first_generation,last_generation) VALUES(?,?,'media',0,?,?,0,0)`, []any{testPodcastID, testEpisodeID, id(5), id(5)}},
			{"chapter image as episode artwork role", `INSERT INTO artwork_roles(podcast_id,episode_key,role,source_generation,role_key,declaration_id,first_generation,last_generation) VALUES(?,?,'media',0,?,?,0,0)`, []any{testPodcastID, testEpisodeID, id(13), id(13)}},
			{"foreign overflow episode", `INSERT INTO companion_overflow VALUES(?,?,0,?,'')`, []any{other, testEpisodeID, hash}},
			{"foreign file intent declaration", `INSERT INTO companion_file_intents(podcast_id,declaration_id,stage,dir_mount,dir_device,dir_inode,source_generation,generation,effective,phase) VALUES(?,?,'stage','1','1','1',0,0,'https://example.invalid/art','receiving')`, []any{other, id(5)}},
			{"prepared intent missing proof", `INSERT INTO companion_file_intents(podcast_id,declaration_id,stage,stage_mount,stage_device,stage_inode,dir_mount,dir_device,dir_inode,source_generation,generation,effective,phase) VALUES(?,?,'stage','1','1','1','1','1','1',0,0,'https://example.invalid/art','prepared')`, []any{testPodcastID, id(5)}},
		} {
			if _, e = tx.Exec(probe.sql, probe.args...); e == nil {
				t.Errorf("direct SQL accepted %s", probe.name)
			}
		}
		return nil
	}))
	catalogueCount(t, r.catalogue, "companion_assets", 0)
}

func TestPublicationDateSQLConstraints(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		tx, e := q.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		for _, statement := range []string{`UPDATE episodes SET published='2026-01-01T00:00:00Z'`, `UPDATE episodes SET published=253402300800000`, `UPDATE episodes SET published=-62167219200001`, `UPDATE episodes SET published=NULL,published_subms=1`, `UPDATE episodes SET first_published=NULL,first_published_subms=1`, `UPDATE episodes SET first_published=0,first_published_subms=1000000`, `UPDATE episodes SET published=0,published_subms=-1`} {
			if _, e = tx.Exec(statement); e == nil {
				t.Errorf("invalid date accepted: %s", statement)
			}
		}
		return nil
	}))
}

func TestOriginalOnlyMediaSQL(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	hash := catalogueDigest([]byte("synthetic original"))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		tx, e := q.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		// An archived recording has exactly one recorded digest and size.
		const archive = `UPDATE episodes SET phase='archived',format=?,ordinal=1,final_size=?,final_sha256=?,hash_origin=? WHERE episode_id=?`
		for _, probe := range [][]any{{"mp3", 18, nil, nil, testEpisodeID}, {nil, 18, hash, "acquired_final", testEpisodeID}, {"mp3", nil, hash, "acquired_final", testEpisodeID}, {"mp3", 18, hash, nil, testEpisodeID}} {
			if _, e = tx.Exec(archive, probe...); e == nil {
				t.Fatalf("SQL admitted an incomplete archived baseline %v", probe)
			}
		}
		_, e = tx.Exec(archive, "mp3", 18, hash, "acquired_final", testEpisodeID)
		return e
	}))
	if !validQualifiedMedia("mp3", "example.mp3") || validQualifiedMedia("mp3", "example.flac") || validQualifiedMedia("unknown", "example.mp3") {
		t.Fatal("runtime accepted an unqualified media name")
	}
}

// SQLite checks the generated child reference when the parent companion file
// record is inserted. Keep the reverse foreign-key lookup indexed, including
// when a complete logical restore inserts many assets before their files.
func TestCompanionFileReferenceIndex(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT rowid FROM companion_assets WHERE file_asset_id=?`, strings.Repeat("a", 64))
		if e != nil {
			return e
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var id, parent, unused int
			var plan string
			if e = rows.Scan(&id, &parent, &unused, &plan); e != nil {
				return e
			}
			if strings.Contains(plan, "SEARCH") && strings.Contains(plan, "companion_file_asset_ref") {
				found = true
			}
		}
		if !found {
			t.Fatal("reverse file foreign key is not indexed")
		}
		return rows.Err()
	}))
}
