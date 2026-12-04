package podcairn

import (
	"context"
	"database/sql"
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

type compiledCatalogueInvariant struct {
	query string
	reads invariantColumns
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
	for _, query := range catalogueInvariantQueries() {
		reads, unknown = make(invariantColumns), false
		rows, e := q.QueryContext(ctx, "EXPLAIN "+query)
		if e != nil {
			return nil, e
		}
		if e = rows.Close(); e != nil || unknown || len(reads) == 0 {
			return nil, errCatalogue
		}
		plan = append(plan, compiledCatalogueInvariant{query, reads})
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
	return &catalogueMutation{plan: *plan, changed: make(invariantColumns)}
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
// No row payload is copied merely to decide dependency relevance.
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
}

func (m *catalogueMutation) validate(ctx context.Context, q catalogueQuery) error {
	if m.full {
		return checkCatalogueInvariants(ctx, q)
	}
	if e := checkCatalogueInvariantVersion(ctx, q); e != nil {
		return e
	}
	for _, check := range m.plan {
		if check.reads.overlaps(m.changed) {
			if e := checkCatalogueInvariant(ctx, q, check.query); e != nil {
				return e
			}
		}
	}
	return nil
}
