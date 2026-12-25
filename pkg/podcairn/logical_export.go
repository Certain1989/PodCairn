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

// The portable encoding has its own version, independent of the source
// schema and outer bundle. The schema identity selects executable-owned DDL
// and column order, never SQL supplied by a backup. INTEGER is lossless and
// BLOB is base64. Future schema transitions can retain this encoding.
const logicalFormatVersion = 1

// Source-version-specific order. A new schema needs its own complete inventory.
func catalogueLogicalTables(version int) []string {
	if !supportedCatalogueVersion(version) {
		return nil
	}
	tables := []string{
		"archive",
		"trusted_network_rules",
		"catalogue_backup_policy",
		"podcasts",
		"feed_credentials",
		"publisher_show_origin",
		"publisher_relocation_hints",
		"acquisition_rules",
		"folder_claims",
		"folder_aliases",
		"episodes",
		"publisher_episode_projection",
		"publisher_identity_links",
		"publisher_deferrals",
		"publisher_deferral_witnesses",
		"path_claims",
		"path_aliases",
		"observations",
		"accepted_items",
		"private_locators",
		"intents",
		"repair_history",
		"staging_holds",
		"artwork_evidence",
		"deletion_intents",
		"deletion_files",
		"artwork_intents",
		"protected_originals",
		"protected_promotions",
		"protected_deletion_dirs",
		"companion_assets",
		"companion_limits",
		"companion_scans",
		"audio_alternates",
		"archived_alternate_sources",
		"repair_alternate_sources",
		"rss_global",
		"rss_podcasts",
		"rss_grants",
		"media_context_restrictions",
		"requalification_retry",
		"upstream_retry",
		"identity_overflow",
		"locator_revalidations",
		"feed_capacity_limits",
		"capacity_revalidations",
		"companion_verifications",
		"companion_declarations",
		"companion_version_links",
		"companion_versions",
		"companion_overflow",
		"companion_files",
		"companion_file_intents",
		"companion_file_observations",
		"companion_blob_repair_previews",
		"companion_blob_repair_history",
		"companion_file_repairs",
		"companion_file_repair_history",
		"wavpack_correction_bindings",
		"wavpack_base_proofs",
		"wavpack_correction_proofs",
		"companion_representation_mimes",
		"companion_intent_mimes",
		"companion_clone_rebindings",
		"companion_audio",
		"companion_intent_audio",
		"supplement_roles",
		"companion_removals",
		"audio_changes",
		"companion_caption_declarations",
		"artwork_roles",
		"admin_labels",
		"admin_label_assignments",
		"notification_settings",
		"notification_incidents",
	}
	if version >= 37 {
		tables = append(tables, "media_assessments", "media_findings", "media_receipts", "feed_absences", "delivery_copies")
	}
	if version >= 38 {
		tables = append(tables, "picture_checks", "unused_locators", "companion_version_policy")
	}
	if version >= 39 {
		tables = append(tables, "acknowledged_problems", "server_answers", "publisher_item_facts")
	}
	return tables
}

// Schema fingerprints prove the DDL; the inventory check independently
// prevents a forgotten table from silently disappearing from a portable copy.
func validateLogicalTableInventory(ctx context.Context, q catalogueQuery, tables []string) error {
	if len(tables) == 0 {
		return errCatalogue
	}
	remaining := make(map[string]bool, len(tables))
	for _, table := range tables {
		if remaining[table] {
			return errCatalogue
		}
		remaining[table] = true
	}
	rows, e := q.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND substr(name,1,7)!='sqlite_'`)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if e = rows.Scan(&name); e != nil {
			return e
		}
		if !remaining[name] {
			return errCatalogue
		}
		delete(remaining, name)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if len(remaining) != 0 {
		return errCatalogue
	}
	return nil
}

type logicalRecord struct {
	Kind          string            `json:"kind"`
	Version       int               `json:"version,omitempty"`
	SchemaVersion int               `json:"schema_version,omitempty"`
	Schema        string            `json:"schema,omitempty"`
	Table         string            `json:"table,omitempty"`
	Values        []json.RawMessage `json:"values,omitempty"`
	Count         int64             `json:"count,omitempty"`
}
type logicalColumn struct{ name, typ string }

func validateLogicalHeader(ctx context.Context, header logicalRecord) error {
	if header.Kind != "header" || header.Version != logicalFormatVersion || !supportedCatalogueVersion(header.SchemaVersion) || len(catalogueLogicalTables(header.SchemaVersion)) == 0 || header.Table != "" || len(header.Values) != 0 || header.Count != 0 {
		return errCatalogue
	}
	want, e := expectedSchemaDigest(ctx, header.SchemaVersion)
	if e != nil || want != header.Schema {
		return errCatalogue
	}
	return nil
}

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

// One row in its JSON form, with the largest value in base64.
const maxLogicalRecord = 3 * maxAcceptedFeedBytes / 2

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
	if e = validateLogicalTableInventory(ctx, conn, logicalTables); e != nil {
		return e
	}
	enc := json.NewEncoder(w)
	header := logicalRecord{Kind: "header", Version: logicalFormatVersion, SchemaVersion: version, Schema: schema}
	if e = validateLogicalHeader(ctx, header); e != nil {
		return e
	}
	if e = enc.Encode(header); e != nil {
		return e
	}
	count, e := exportLogicalRows(ctx, conn, w, logicalTables)
	if e != nil {
		return e
	}
	return enc.Encode(logicalRecord{Kind: "end", Count: count})
}

// The row stream is also used to prove migration preserves every preexisting row.
func exportLogicalRows(ctx context.Context, conn catalogueQuery, w io.Writer, tables []string) (int64, error) {
	var count int64
	for _, table := range tables {
		cols, e := logicalColumns(ctx, conn, table)
		if e != nil {
			return 0, e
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
		if strictJSONDocument(s.Bytes(), &rec) != nil {
			return rec, errCatalogue
		}
		return rec, nil
	}
	header, e := read()
	if e != nil || header.SchemaVersion != c.version || validateLogicalHeader(ctx, header) != nil {
		return errCatalogue
	}
	logicalTables := catalogueLogicalTables(header.SchemaVersion)
	return c.writeValidated(ctx, func(tx *sql.Tx) error {
		if e := validateLogicalTableInventory(ctx, tx, logicalTables); e != nil {
			return e
		}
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
			if rec.Version != 0 || rec.SchemaVersion != 0 || rec.Schema != "" {
				return errCatalogue
			}
			if rec.Kind == "end" {
				if rec.Count != count || rec.Table != "" || len(rec.Values) != 0 || s.Scan() || s.Err() != nil {
					return errCatalogue
				}
				break
			}
			if rec.Kind != "row" || rec.Count != 0 || count == math.MaxInt64 || ctx.Err() != nil {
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
		return validateAdminLabels(ctx, tx)
	}, checkCatalogueInvariants)
}
