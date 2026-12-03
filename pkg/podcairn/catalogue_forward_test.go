package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Exercise the real stopped-writer transition path with a test-only future
// schema. This does not register a production migration or admit future
// catalogues to the running application.
func TestCatalogueSyntheticForwardTransition(t *testing.T) {
	ctx := context.Background()
	const next = catalogueVersion + 1
	const ddl = `CREATE TABLE future_metadata (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id), label TEXT NOT NULL) STRICT;`
	for _, scenario := range []string{"rollback-retry", "destination-refusal", "foreign-backup", "wrong-direction"} {
		t.Run(scenario, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			original := filepath.Join(media, "Example", "retained.mp3")
			catMust(t, os.Mkdir(filepath.Dir(original), 0750))
			catMust(t, os.WriteFile(original, []byte("synthetic retained bytes"), 0640))
			oldInfo, err := os.Stat(original)
			catMust(t, err)
			before, err := os.ReadFile(filepath.Join(config, catalogueName))
			catMust(t, err)
			var rows bytes.Buffer
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				_, err := exportLogicalRows(ctx, q, &rows, catalogueLogicalTables(catalogueVersion), catalogueVersion)
				return err
			}))
			// Independently construct the intended destination schema. Its
			// fingerprint is not obtained from the migrated database.
			expected, err := sql.Open("sqlite", ":memory:")
			catMust(t, err)
			defer expected.Close()
			expected.SetMaxOpenConns(1)
			catMust(t, applyCatalogueSchema(ctx, expected.ExecContext, catalogueVersion))
			_, err = expected.ExecContext(ctx, ddl)
			catMust(t, err)
			digest, err := schemaDigest(ctx, expected)
			catMust(t, err)
			validate := func(ctx context.Context, q catalogueQuery) error {
				if err := validateCatalogueStructure(ctx, q, r.id, false, true, next, digest); err != nil {
					return err
				}
				var got bytes.Buffer
				if _, err := exportLogicalRows(ctx, q, &got, catalogueLogicalTables(catalogueVersion), catalogueVersion); err != nil {
					return err
				}
				if !bytes.Equal(rows.Bytes(), got.Bytes()) {
					return errUpgradeSchema
				}
				var label string
				if err := q.QueryRowContext(ctx, `SELECT label FROM future_metadata WHERE podcast_id=?`, testPodcastID).Scan(&label); err != nil || label != "retained" {
					return errUpgradeSchema
				}
				return nil
			}
			change := func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, ddl); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO future_metadata VALUES(?,'retained')`, testPodcastID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `PRAGMA user_version=19`)
				return err
			}
			backup := filepath.Join(config, "backups", "catalogue-v18-to-v19", catalogueName)
			assertOld := func() {
				t.Helper()
				if r.catalogue.version != catalogueVersion || r.catalogue.recoveryRequired() {
					t.Fatal("rollback lost usable source schema")
				}
				catMust(t, r.catalogue.fullIntegrity(ctx))
				assertUpgradeBytes(t, filepath.Join(config, catalogueName), before)
				assertUpgradeBytes(t, original, []byte("synthetic retained bytes"))
			}
			switch scenario {
			case "wrong-direction":
				if err := commitCatalogueTransition(ctx, r, catalogueVersion, nil, change, validate); !errors.Is(err, errUpgradeSchema) {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Dir(backup)); !os.IsNotExist(err) {
					t.Fatal("unsupported transition created backup")
				}
				assertOld()
				return
			case "foreign-backup":
				catMust(t, os.MkdirAll(filepath.Dir(backup), 0700))
				catMust(t, os.WriteFile(backup, []byte("foreign"), 0600))
				if err := commitCatalogueTransition(ctx, r, next, nil, change, validate); !errors.Is(err, errUpgradeBackup) {
					t.Fatal(err)
				}
				assertOld()
				assertUpgradeBytes(t, backup, []byte("foreign"))
				return
			case "destination-refusal":
				// A syntactically valid migration that silently changes a
				// retained record must fail before commit.
				bad := func(tx *sql.Tx) error {
					if err := change(tx); err != nil {
						return err
					}
					_, err := tx.Exec(`UPDATE episodes SET first_title='lost original title'`)
					return err
				}
				if err := commitCatalogueTransition(ctx, r, next, nil, bad, validate); !errors.Is(err, errUpgradeSchema) {
					t.Fatal(err)
				}
			case "rollback-retry":
				bad := func(tx *sql.Tx) error {
					if err := change(tx); err != nil {
						return err
					}
					_, err := tx.Exec(`SELECT * FROM nonexistent_future_table`)
					return err
				}
				if err := commitCatalogueTransition(ctx, r, next, nil, bad, validate); !errors.Is(err, errUpgradeSchema) {
					t.Fatal(err)
				}
			}
			assertOld()
			assertUpgradeBytes(t, backup, before)
			backupInfo, err := os.Stat(backup)
			catMust(t, err)
			// Reopen the original schema after failure, then reuse the
			// exact independently verified backup instead of replacing it.
			catMust(t, r.Close())
			r, err = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, err)
			defer r.Close()
			catMust(t, commitCatalogueTransition(ctx, r, next, nil, change, validate))
			if r.catalogue.version != next || r.catalogue.recoveryRequired() {
				t.Fatal("future transition did not commit")
			}
			assertUpgradeBytes(t, backup, before)
			newBackup, err := os.Stat(backup)
			catMust(t, err)
			if !os.SameFile(backupInfo, newBackup) {
				t.Fatal("verified backup was replaced")
			}
			newInfo, err := os.Stat(original)
			catMust(t, err)
			if !os.SameFile(oldInfo, newInfo) {
				t.Fatal("schema migration changed media identity")
			}
			catMust(t, r.Close())
			// The current application must not recognize the synthetic
			// future schema as a supported catalogue.
			committed, err := os.ReadFile(filepath.Join(config, catalogueName))
			catMust(t, err)
			if bad, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
				bad.Close()
				t.Fatal("unregistered future schema accepted")
			}
			assertUpgradeBytes(t, filepath.Join(config, catalogueName), committed)
		})
	}
}
