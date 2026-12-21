package podcairn

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// openCatalogueCopy opens an unadmitted copy of a seeded synthetic catalogue
// for structural probes that the admitted writer must never perform.
func openCatalogueCopy(t *testing.T) (*sql.DB, string, string) {
	t.Helper()
	r, config, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	raw, err := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, err)
	path := filepath.Join(t.TempDir(), catalogueName)
	catMust(t, os.WriteFile(path, raw, 0600))
	db, err := sql.Open("sqlite", path)
	catMust(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db, path, r.id
}

func TestCatalogueApplicationIdentity(t *testing.T) {
	ctx := t.Context()
	db, path, id := openCatalogueCopy(t)
	want, err := buildExpectedSchemaDigest(ctx, catalogueVersion)
	catMust(t, err)
	header := func() (int, error) {
		f, err := os.Open(path)
		catMust(t, err)
		defer f.Close()
		return catalogueHeaderVersion(f)
	}
	if version, err := header(); err != nil || version != catalogueVersion {
		t.Fatalf("canonical header refused: %d %v", version, err)
	}
	catMust(t, validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want))
	for _, foreign := range []int64{0, 0x50435331} {
		_, err = db.ExecContext(ctx, "PRAGMA application_id="+strconv.FormatInt(foreign, 10))
		catMust(t, err)
		if _, err := header(); !errors.Is(err, errCatalogue) {
			t.Fatalf("header admitted application id %#x: %v", foreign, err)
		}
		if err := validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want); !errors.Is(err, errCatalogue) {
			t.Fatalf("structure admitted application id %#x: %v", foreign, err)
		}
	}
	_, err = db.ExecContext(ctx, "PRAGMA application_id="+strconv.FormatInt(catalogueApplicationID, 10))
	catMust(t, err)
	catMust(t, validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want))
}

func TestCatalogueIdentityToleratesOnlyPlannerStatistics(t *testing.T) {
	ctx := t.Context()
	db, _, id := openCatalogueCopy(t)
	want, err := buildExpectedSchemaDigest(ctx, catalogueVersion)
	catMust(t, err)
	_, err = db.ExecContext(ctx, "ANALYZE")
	catMust(t, err)
	var stats int
	catMust(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name='sqlite_stat1'").Scan(&stats))
	if stats != 1 {
		t.Fatal("ANALYZE did not create planner statistics")
	}
	catMust(t, validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want))
	for _, object := range [][2]string{
		{"CREATE TABLE extra(x)", "DROP TABLE extra"},
		{"CREATE INDEX extra_index ON podcasts(next_ordinal)", "DROP INDEX extra_index"},
		{"CREATE VIEW extra_view AS SELECT 1", "DROP VIEW extra_view"},
	} {
		_, err = db.ExecContext(ctx, object[0])
		catMust(t, err)
		if err := validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want); !errors.Is(err, errCatalogue) {
			t.Fatalf("schema identity admitted %q: %v", object[0], err)
		}
		_, err = db.ExecContext(ctx, object[1])
		catMust(t, err)
	}
	catMust(t, validateCatalogueStructure(ctx, db, id, false, true, catalogueVersion, want))
}

func TestCatalogueReasonCodeConstraints(t *testing.T) {
	ctx := t.Context()
	db, _, _ := openCatalogueCopy(t)
	probe := func(statement string, value any) error {
		tx, err := db.BeginTx(ctx, nil)
		catMust(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, statement, value)
		return err
	}
	for _, statement := range []string{
		`UPDATE podcasts SET held_reason=?`,
		`UPDATE episodes SET phase='held',error_code=?`,
	} {
		for _, valid := range []string{"identity-or-namespace-unverified", "http-status", "a", strings.Repeat("z", 64)} {
			if err := probe(statement, valid); err != nil {
				t.Errorf("%s refused reason code %q: %v", statement, valid, err)
			}
		}
		for _, invalid := range []string{"", "Upper", "two words", "under_score", "colon:", "é", strings.Repeat("z", 65)} {
			if err := probe(statement, invalid); err == nil {
				t.Errorf("%s accepted reason %q", statement, invalid)
			}
		}
	}
	// The remaining reason columns share the same constraint text; their
	// tables need full lifecycle rows, so assert the declared constraint.
	for _, column := range []struct{ table, column string }{
		{"deletion_intents", "held_reason"}, {"intents", "held_reason"}, {"observations", "reason"},
	} {
		var ddl string
		catMust(t, db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?", column.table).Scan(&ddl))
		token := "length(" + column.column + ") BETWEEN 1 AND 64 AND " + column.column + " NOT GLOB '*[^a-z0-9-]*'"
		if !strings.Contains(ddl, token) {
			t.Errorf("%s.%s lacks the reason-code constraint", column.table, column.column)
		}
	}
	var aliases string
	catMust(t, db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='path_aliases'").Scan(&aliases))
	if !strings.Contains(aliases, "CHECK(reason IN ('nonportable-name','portable-alias'))") {
		t.Error("path alias reasons are not enumerated")
	}
}

// Every recorded file size or byte reservation carries the structural
// ceiling (or a tighter bound); Go enforces the operational limits. The
// verification byte total is a per-pass counter over many files, not a size.
func TestCatalogueSizeColumnsHaveStructuralCeiling(t *testing.T) {
	ctx := t.Context()
	db, _, _ := openCatalogueCopy(t)
	rows, err := db.QueryContext(ctx, `SELECT m.name,m.sql,c.name FROM sqlite_schema m JOIN pragma_table_info(m.name) c
		WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%' AND (c.name LIKE '%size' OR c.name LIKE '%\_bytes' ESCAPE '\')`)
	catMust(t, err)
	defer rows.Close()
	columns := 0
	for rows.Next() {
		var table, ddl, column string
		catMust(t, rows.Scan(&table, &ddl, &column))
		if table == "archive" && column == "verification_bytes" {
			continue
		}
		columns++
		if !sizeColumnCeiling(ddl, column) {
			t.Errorf("%s.%s has no structural size ceiling", table, column)
		}
	}
	catMust(t, rows.Err())
	if columns < 20 {
		t.Fatalf("size column inventory too small: %d", columns)
	}
	// A bound in a conditional table CHECK leaves other rows uncapped.
	for _, ddl := range []string{
		"CREATE TABLE t(\n    kind TEXT,\n    x_size INTEGER,\n    CHECK(kind!='a' OR x_size<=1099511627776)\n)",
		"CREATE TABLE t(\n    kind TEXT,\n    x_size INTEGER CHECK(kind!='a' OR x_size<=1099511627776)\n)",
		"CREATE TABLE t(\n    x_size INTEGER CHECK(x_size<=10995116277760)\n)",
	} {
		if sizeColumnCeiling(ddl, "x_size") {
			t.Errorf("conditional or wider bound accepted: %s", ddl)
		}
	}
	if !sizeColumnCeiling("CREATE TABLE t(\n    x_size INTEGER CHECK(x_size IS NULL OR x_size BETWEEN 0 AND 1099511627776)\n)", "x_size") {
		t.Error("nullable unconditional bound refused")
	}
}

// The ceiling must be an unconditional check in the column's own
// definition, not anywhere in the table text.
func sizeColumnCeiling(ddl, column string) bool {
	defs := regexp.MustCompile(`(?m)^\s*`+regexp.QuoteMeta(column)+`\s+INTEGER\b.*$`).FindAllString(ddl, -1)
	if len(defs) != 1 {
		return false
	}
	def := strings.ReplaceAll(defs[0], column+" IS NULL OR ", "")
	bound := regexp.MustCompile(`\b` + regexp.QuoteMeta(column) + `\s*(<=\s*(1099511627776|10485760)\b|BETWEEN\s+\d+\s+AND\s+(1099511627776\b|10485760\b|reserved_bytes\b))`)
	return !strings.Contains(strings.ToUpper(def), " OR ") && bound.MatchString(def)
}
