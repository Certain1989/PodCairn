package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Exercise the real stopped-writer transition path with a test-only future
// schema. This does not register a production migration or admit future
// catalogues to the running application.
func TestCatalogueSyntheticForwardTransition(t *testing.T) {
	ctx := t.Context()
	const next = catalogueVersion + 1
	const ddl = `CREATE TABLE future_metadata (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id), label TEXT NOT NULL) STRICT;`
	for _, scenario := range []string{"rollback-retry", "destination-refusal", "foreign-backup", "partial-backup", "symlink-backup", "wrong-binding-backup", "insufficient-space", "late-preflight-refusal", "wrong-direction", "populated"} {
		t.Run(scenario, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			original := filepath.Join(media, "Example", "retained.mp3")
			catMust(t, os.Mkdir(filepath.Dir(original), 0750))
			expectedOriginalBytes := []byte("synthetic retained bytes")
			if scenario == "populated" {
				// Use a normally acquired, owned original and retained notes,
				// with a second pending episode and real grant verifiers.
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
				first := sampleItem("owned", "Owned original", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/owned.mp3")
				first.Description = "Synthetic preserved publisher notes"
				pending := sampleItem("pending", "Pending original", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/pending.mp3")
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(first)))
				fixtureBytes, err := os.ReadFile("testdata/media/plain.mp3")
				catMust(t, err)
				client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return syntheticResponse(req, fixtureBytes, "audio/mpeg"), nil
				})
				j, err := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, err)
				catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
				v, err := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
				catMust(t, err)
				if v.protected {
					t.Fatal("ordinary fixture unexpectedly private")
				}
				original = filepath.Join(media, v.folder, v.name)
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(first, pending)))
				g := newRSSNativeTLS(t, r)
				g.action(t, "/settings/distribution", "enable", "", 303)
				manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
				g.action(t, manage, "enable", "", 303)
				g.action(t, manage, "create", "", 200)
				issueURLGrant(t, g, testPodcastID, "")
				g.server.Close()
				g.delivery.stopAndWait()
				catalogueCount(t, r.catalogue, "rss_grants", 2)
				catalogueCount(t, r.catalogue, "episodes", 2)
				catalogueCount(t, r.catalogue, "companion_assets", 1)
				expectedOriginalBytes = fixtureBytes
			} else {
				catMust(t, os.WriteFile(original, expectedOriginalBytes, 0640))
			}
			// Establish the original from the independent fixture before any transition.
			assertUpgradeBytes(t, original, expectedOriginalBytes)
			oldInfo, err := os.Stat(original)
			catMust(t, err)
			before, err := os.ReadFile(filepath.Join(config, catalogueName))
			catMust(t, err)
			var rows bytes.Buffer
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				_, err := exportLogicalRows(ctx, q, &rows, catalogueLogicalTables(catalogueVersion))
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
				if _, err := exportLogicalRows(ctx, q, &got, catalogueLogicalTables(catalogueVersion)); err != nil {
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
				_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", next))
				return err
			}
			// Fault/refusal phase: the original schema, bytes and backup ownership must survive.
			backup := filepath.Join(config, "backups", fmt.Sprintf("catalogue-v%d-to-v%d", catalogueVersion, next), catalogueName)
			assertOld := func() {
				t.Helper()
				if r.catalogue.version != catalogueVersion || r.catalogue.recoveryRequired() {
					t.Fatal("rollback lost usable source schema")
				}
				catMust(t, r.catalogue.fullIntegrity(ctx))
				assertUpgradeBytes(t, filepath.Join(config, catalogueName), before)
				assertUpgradeBytes(t, original, expectedOriginalBytes)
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
			case "partial-backup", "symlink-backup", "wrong-binding-backup":
				catMust(t, os.MkdirAll(filepath.Dir(backup), 0700))
				var existing []byte
				switch scenario {
				case "partial-backup":
					existing = before[:len(before)/2]
					catMust(t, os.WriteFile(backup, existing, 0600))
				case "symlink-backup":
					catMust(t, os.Symlink(filepath.Join(config, catalogueName), backup))
				case "wrong-binding-backup":
					other, otherConfig, _ := syntheticArchive(t)
					catMust(t, other.Close())
					existing, err = os.ReadFile(filepath.Join(otherConfig, catalogueName))
					catMust(t, err)
					catMust(t, os.WriteFile(backup, existing, 0600))
				}
				if err := commitCatalogueTransition(ctx, r, next, nil, change, validate); !errors.Is(err, errUpgradeBackup) {
					t.Fatal(err)
				}
				assertOld()
				if scenario == "symlink-backup" {
					target, err := os.Readlink(backup)
					catMust(t, err)
					if target != filepath.Join(config, catalogueName) {
						t.Fatal("backup symlink changed")
					}
				} else {
					assertUpgradeBytes(t, backup, existing)
				}
				return
			case "insufficient-space":
				avail, total, err := availableDisk(r.config)
				catMust(t, err)
				n := avail - max(maxEpisodeBytes, total/20) - (16 << 20)
				if n <= 0 {
					t.Skip("fixture lacks space to simulate reservation")
				}
				release, err := reserveSharedDisk(r.config, n)
				catMust(t, err)
				defer release()
				if err := commitCatalogueTransition(ctx, r, next, nil, change, validate); !errors.Is(err, errUpgradeBackup) {
					t.Fatal(err)
				}
				if _, err := os.Lstat(backup); !os.IsNotExist(err) {
					t.Fatal("backup created despite failed admission")
				}
				assertOld()
				return
			case "late-preflight-refusal":
				checks := 0
				preflight := func() error {
					checks++
					if checks == 2 {
						return errUpgradeHeld
					}
					return nil
				}
				if err := commitCatalogueTransition(ctx, r, next, preflight, change, validate); !errors.Is(err, errUpgradeHeld) {
					t.Fatal(err)
				}
				if checks != 2 {
					t.Fatal("missing postbackup preflight")
				}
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
			if scenario == "populated" {
				// Create the verified backup, then exercise the same reopen/reuse
				// path as a previously interrupted transition.
				catMust(t, verifyUpgradeBackup(ctx, r, next))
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
			assertUpgradeBytes(t, original, expectedOriginalBytes)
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
