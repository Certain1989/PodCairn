package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestPortableLogicalFormatAdmission(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	var stream bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &stream))
	first, rows, ok := bytes.Cut(stream.Bytes(), []byte("\n"))
	if !ok {
		t.Fatal("missing header")
	}
	var header logicalRecord
	catMust(t, json.Unmarshal(first, &header))
	if header.Version != logicalFormatVersion || header.SchemaVersion != catalogueVersion || header.Version == header.SchemaVersion || backupBundleVersion == logicalFormatVersion {
		t.Fatal("logical format is not independently versioned")
	}
	catMust(t, validateLogicalHeader(ctx, header))
	for _, tc := range []struct {
		name   string
		change func(*logicalRecord)
	}{
		{"missing-encoding", func(h *logicalRecord) { h.Version = 0 }},
		{"future-encoding", func(h *logicalRecord) { h.Version++ }},
		{"provisional-encoding", func(h *logicalRecord) { h.Version = catalogueVersion; h.SchemaVersion = 0 }},
		{"unknown-schema", func(h *logicalRecord) { h.SchemaVersion = 18 }},
		{"future-schema", func(h *logicalRecord) { h.SchemaVersion++ }},
		{"wrong-fingerprint", func(h *logicalRecord) { h.Schema = catalogueDigest([]byte("synthetic other schema")) }},
		{"ambiguous-header", func(h *logicalRecord) { h.Table = "archive" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "config")))
			catMust(t, e)
			defer d.Close()
			c, e := initCatalogueVersion(ctx, d, r.id, r.permissions, header.SchemaVersion)
			catMust(t, e)
			defer c.Close()
			var before, after bytes.Buffer
			catMust(t, exportLogical(ctx, c, &before))
			h := header
			tc.change(&h)
			var changed bytes.Buffer
			catMust(t, json.NewEncoder(&changed).Encode(h))
			changed.Write(rows)
			if e = importLogical(ctx, c, &changed); e == nil {
				t.Fatal("unsupported or ambiguous logical format admitted")
			}
			catMust(t, exportLogical(ctx, c, &after))
			if !bytes.Equal(before.Bytes(), after.Bytes()) {
				t.Fatal("refusal changed destination catalogue")
			}
			catMust(t, importLogical(ctx, c, bytes.NewReader(stream.Bytes())))
			after.Reset()
			catMust(t, exportLogical(ctx, c, &after))
			if !bytes.Equal(stream.Bytes(), after.Bytes()) {
				t.Fatal("logical roundtrip changed source evidence")
			}
		})
	}
}

func TestPortableLogicalTableInventory(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	tables := catalogueLogicalTables(catalogueVersion)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		catMust(t, validateLogicalTableInventory(ctx, q, tables))
		for _, invalid := range [][]string{nil, tables[1:], append(append([]string(nil), tables...), tables[0]), append(append([]string(nil), tables...), "not_a_table"), catalogueLogicalTables(catalogueVersion + 1)} {
			if validateLogicalTableInventory(ctx, q, invalid) == nil {
				t.Fatal("incomplete or ambiguous inventory accepted")
			}
		}
		return nil
	}))
}
