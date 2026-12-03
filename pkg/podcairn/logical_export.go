package podcairn

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
)

// Versioned streaming JSON records. Column order comes from the verified
// schema, never SQL from the input. INTEGER is lossless and BLOB is base64.
var logicalTablesV2 = []string{"archive", "podcasts", "folder_claims", "folder_aliases", "episodes", "path_claims", "path_aliases", "observations", "accepted_items", "private_locators", "intents", "repair_history", "staging_holds"}

func catalogueLogicalTables(version int) []string {
	tables := append([]string{}, logicalTablesV2...)
	if version >= 3 {
		tables = append(tables, "artwork_evidence", "deletion_intents", "deletion_files")
	}
	if version >= 4 {
		tables = append(tables, "artwork_intents", "protected_originals", "protected_promotions", "protected_deletion_dirs", "companion_assets", "companion_limits", "companion_scans", "audio_alternates", "archived_alternate_sources", "repair_alternate_sources", "rss_global", "rss_podcasts", "rss_grants", "media_context_restrictions", "requalification_retry", "upstream_retry", "identity_overflow", "locator_revalidations", "feed_capacity_limits", "capacity_revalidations")
	}
	if version >= 5 {
		tables = append(tables, "companion_verifications", "companion_verification_schedule")
	}
	if version >= 6 {
		tables = append(tables, "companion_declarations", "companion_versions")
	}
	if version >= 7 {
		tables = append(tables, "companion_overflow")
	}
	if version >= 8 {
		tables = append(tables, "companion_files", "companion_file_intents", "companion_file_observations")
	}
	if version >= 9 {
		tables = append(tables, "companion_blob_repair_previews", "companion_blob_repair_history", "companion_file_repairs", "companion_file_repair_history")
	}
	if version >= 10 {
		tables = append(tables, "wavpack_correction_bindings", "wavpack_base_proofs", "wavpack_correction_proofs")
	}
	if version >= 11 {
		tables = append(tables, "companion_representation_mimes", "companion_intent_mimes")
	}
	if version >= 12 {
		tables = append(tables, "companion_clone_rebindings")
	}
	if version >= 15 {
		tables = append(tables, "companion_caption_declarations")
	}
	if version >= 16 {
		tables = append(tables, "show_artwork_roles")
	}
	if version >= 17 {
		tables = append(tables, "admin_labels", "admin_label_assignments")
	}
	return tables
}

type logicalRecord struct {
	Kind    string            `json:"kind"`
	Version int               `json:"version,omitempty"`
	Schema  string            `json:"schema,omitempty"`
	Table   string            `json:"table,omitempty"`
	Values  []json.RawMessage `json:"values,omitempty"`
	Count   int64             `json:"count,omitempty"`
}
type logicalColumn struct{ name, typ string }

func logicalColumns(ctx context.Context, q catalogueQuery, table string) ([]logicalColumn, error) {
	rows, e := q.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var cols []logicalColumn
	for rows.Next() {
		var id, nn, pk int
		var name, typ string
		var def any
		if e = rows.Scan(&id, &name, &typ, &nn, &def, &pk); e != nil {
			return nil, e
		}
		cols = append(cols, logicalColumn{name, typ})
	}
	if len(cols) == 0 {
		return nil, errCatalogue
	}
	return cols, rows.Err()
}

const maxLogicalRecord = 16 << 20

func exportLogical(ctx context.Context, c *catalogue, w io.Writer) error {
	return c.read(ctx, func(conn *sql.Conn) error { return exportLogicalQuery(ctx, conn, w) })
}
func exportLogicalQuery(ctx context.Context, conn catalogueQuery, w io.Writer) error {
	schema, e := schemaDigest(ctx, conn)
	if e != nil {
		return e
	}
	var version int
	if conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || !supportedCatalogueVersion(version) {
		return errCatalogue
	}
	logicalTables := catalogueLogicalTables(version)
	enc := json.NewEncoder(w)
	if e = enc.Encode(logicalRecord{Kind: "header", Version: version, Schema: schema}); e != nil {
		return e
	}
	count, e := exportLogicalRows(ctx, conn, w, logicalTables, version)
	if e != nil {
		return e
	}
	return enc.Encode(logicalRecord{Kind: "end", Count: count})
}

// The row stream is also used to prove migration preserves every preexisting row.
func exportLogicalRows(ctx context.Context, conn catalogueQuery, w io.Writer, tables []string, version int) (int64, error) {
	var count int64
	for _, table := range tables {
		cols, e := logicalColumns(ctx, conn, table)
		if e != nil {
			return 0, e
		}
		if table == "rss_grants" && version < 18 {
			// Compare only preexisting columns when upgrading to typed grants.
			oldNames := []string{"grant_id", "podcast_id", "salt", "verifier", "created_at", "client_label"}
			if len(cols) != len(oldNames) && len(cols) != len(oldNames)+2 {
				return 0, errCatalogue
			}
			for i, name := range oldNames {
				if cols[i].name != name {
					return 0, errCatalogue
				}
			}
			if len(cols) > len(oldNames) && (cols[6].name != "credential_type" || cols[7].name != "restore_pending") {
				return 0, errCatalogue
			}
			cols = cols[:len(oldNames)]
		}
		names := make([]string, len(cols))
		for i, col := range cols {
			names[i] = col.name
		}
		rows, e := conn.QueryContext(ctx, "SELECT "+strings.Join(names, ",")+" FROM "+table+" ORDER BY "+strings.Join(names, ","))
		if e != nil {
			return 0, e
		}
		for rows.Next() {
			if ctx.Err() != nil || count == math.MaxInt64 {
				rows.Close()
				return 0, errBudget
			}
			count++
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if e = rows.Scan(ptrs...); e != nil {
				rows.Close()
				return 0, e
			}
			rec := logicalRecord{Kind: "row", Table: table, Values: make([]json.RawMessage, len(cols))}
			for i, v := range values {
				raw, e := json.Marshal(v)
				if e != nil {
					rows.Close()
					return 0, e
				}
				rec.Values[i] = raw
			}
			raw, e := json.Marshal(rec)
			if e != nil || len(raw) > maxLogicalRecord {
				rows.Close()
				return 0, errBudget
			}
			if _, e = w.Write(append(raw, '\n')); e != nil {
				rows.Close()
				return 0, e
			}
		}
		e = rows.Err()
		ce := rows.Close()
		if e != nil {
			return 0, e
		}
		if ce != nil {
			return 0, ce
		}
	}
	return count, nil
}

// Only a new pending catalogue may receive an import. The restore caller
// must hold original in-flight identities before activating a copied archive.
func importLogical(ctx context.Context, c *catalogue, reader io.Reader) error {
	return importLogicalBounded(ctx, c, reader, 64<<20)
}
func importLogicalBounded(ctx context.Context, c *catalogue, reader io.Reader, maxDatabaseBytes int64) error {
	s := bufio.NewScanner(reader)
	s.Buffer(make([]byte, 64<<10), maxLogicalRecord+1)
	read := func() (logicalRecord, error) {
		var rec logicalRecord
		if !s.Scan() {
			if s.Err() != nil {
				return rec, s.Err()
			}
			return rec, io.ErrUnexpectedEOF
		}
		if strictLegacyJSON(s.Bytes(), &rec) != nil {
			return rec, errCatalogue
		}
		return rec, nil
	}
	header, e := read()
	if e != nil || header.Kind != "header" || header.Version != c.version {
		return errCatalogue
	}
	logicalTables := catalogueLogicalTables(c.version)
	schema, e := expectedSchemaDigest(ctx, c.version)
	if e != nil || schema != header.Schema {
		return errCatalogue
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		var pageSize, pages int64
		if e := tx.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); e != nil || pageSize <= 0 || maxDatabaseBytes < pageSize {
			return errBudget
		}
		if e := tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); e != nil || pages > maxDatabaseBytes/pageSize {
			return errBudget
		}
		var capPages int64
		if e := tx.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", maxDatabaseBytes/pageSize)).Scan(&capPages); e != nil || capPages > maxDatabaseBytes/pageSize {
			return errBudget
		}
		var state string
		var podcasts int
		if tx.QueryRowContext(ctx, "SELECT state FROM archive").Scan(&state) != nil || state != "pending" || tx.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&podcasts) != nil || podcasts != 0 {
			return errCatalogue
		}
		if _, e = tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM archive WHERE singleton=1"); e != nil {
			return e
		}
		var count int64
		tableIndex := -1
		var cols []logicalColumn
		var insert string
		for {
			rec, e := read()
			if e != nil {
				return e
			}
			if rec.Kind == "end" {
				if rec.Count != count || s.Scan() || s.Err() != nil {
					return errCatalogue
				}
				break
			}
			if rec.Kind != "row" || count == math.MaxInt64 || ctx.Err() != nil {
				return errCatalogue
			}
			count++
			if tableIndex < 0 || logicalTables[tableIndex] != rec.Table {
				found := -1
				for i := tableIndex + 1; i < len(logicalTables); i++ {
					if logicalTables[i] == rec.Table {
						found = i
						break
					}
				}
				if found < 0 {
					return errCatalogue
				}
				tableIndex = found
				cols, e = logicalColumns(ctx, tx, rec.Table)
				if e != nil {
					return e
				}
				names := make([]string, len(cols))
				qs := make([]string, len(cols))
				for i, col := range cols {
					names[i] = col.name
					qs[i] = "?"
				}
				insert = "INSERT INTO " + rec.Table + "(" + strings.Join(names, ",") + ") VALUES(" + strings.Join(qs, ",") + ")"
			}
			if len(rec.Values) != len(cols) {
				return errCatalogue
			}
			args := make([]any, len(cols))
			for i, col := range cols {
				raw := rec.Values[i]
				if string(raw) == "null" {
					continue
				}
				switch col.typ {
				case "INTEGER":
					var v int64
					if json.Unmarshal(raw, &v) != nil {
						return errCatalogue
					}
					args[i] = v
				case "TEXT":
					var v string
					if json.Unmarshal(raw, &v) != nil {
						return errCatalogue
					}
					args[i] = v
				case "BLOB":
					var v string
					if json.Unmarshal(raw, &v) != nil {
						return errCatalogue
					}
					b, e := base64.StdEncoding.Strict().DecodeString(v)
					if e != nil {
						return errCatalogue
					}
					args[i] = b
				default:
					return errCatalogue
				}
			}
			if _, e = tx.ExecContext(ctx, insert, args...); e != nil {
				return e
			}
		}
		var id string
		if tx.QueryRowContext(ctx, "SELECT archive_id FROM archive WHERE singleton=1").Scan(&id) != nil || id != c.archiveID {
			return errCatalogue
		}
		if c.version >= 17 {
			return validateAdminLabels(ctx, tx)
		}
		return nil
	})
}
