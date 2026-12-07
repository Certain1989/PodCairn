package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A real backup, not a hand-constructed future-format bundle, is restored
// through the executable-owned transition boundary. The successor DDL is
// deliberately test-only; the current binary still refuses to run it.
func TestRestoreForwardBaseline(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	fixture := remapFixture(t, r, cfg)
	// Keep a prepared but interrupted publication alongside archived originals.
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, os.Chmod(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET current_locator='https://example.invalid/audio',locator_source_generation=0 WHERE episode_id=?`, testEpisodeID)
		return e
	}))
	intent, e := beginAcquisition(ctx, r.catalogue, testEpisodeID, 0, 0)
	catMust(t, e)
	data := syntheticPrepared(t, r, intent)
	stop := errors.New("synthetic publication interruption")
	if e = finishAcquisition(ctx, r, intent, func(step string) error {
		if step == "after-link" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	in, e := loadAcquisitionIntent(ctx, r.catalogue, intent)
	catMust(t, e)
	var published string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE folder_name=?`, filepath.Dir(fixture.Audio)).Scan(&published)
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(published) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	g.action(t, manage, "create", "", 200)
	issueURLGrant(t, g, published, "")
	g.server.Close()
	g.delivery.stopAndWait()
	catalogueCount(t, r.catalogue, "rss_grants", 2)
	catalogueCount(t, r.catalogue, "intents", 1)
	archiveID := r.id
	var original bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &original))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	manifest, e := os.ReadFile(filepath.Join(backup, backupManifestName))
	catMust(t, e)
	assertUpgradeBytes(t, filepath.Join(backup, logicalExportName), original.Bytes())
	const next = catalogueVersion + 1
	const ddl = `CREATE TABLE future_metadata (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id), label TEXT NOT NULL) STRICT;`
	expected, e := sql.Open("sqlite", ":memory:")
	catMust(t, e)
	defer expected.Close()
	expected.SetMaxOpenConns(1)
	catMust(t, applyCatalogueSchema(ctx, expected.ExecContext, catalogueVersion))
	_, e = expected.ExecContext(ctx, ddl)
	catMust(t, e)
	digest, e := schemaDigest(ctx, expected)
	catMust(t, e)
	tables := catalogueLogicalTables(catalogueVersion)
	rows := func(q catalogueQuery) []byte {
		t.Helper()
		var b bytes.Buffer
		_, e := exportLogicalRows(ctx, q, &b, tables)
		catMust(t, e)
		return b.Bytes()
	}
	change := func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, ddl); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO future_metadata VALUES(?,'retained')`, published); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", next))
		return e
	}
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			// A regular same-version restore is the independent expected set of all
			// baseline rows after the required conservative restore-state changes.
			control := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, control, backup, false, logical))
			c, e := acquireArchiveRoots(ctx, control.ConfigDir, control.MediaDir, false)
			catMust(t, e)
			var want []byte
			catMust(t, c.catalogue.read(ctx, func(q *sql.Conn) error { want = rows(q); return nil }))
			catMust(t, c.Close())
			for _, reject := range []bool{true, false} {
				t.Run(fmt.Sprintf("reject=%t", reject), func(t *testing.T) {
					target := emptyRestoreTargets(t, cfg)
					called := false
					transition := func(ctx context.Context, r *archiveRoots) error {
						called = true
						var before []byte
						catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { before = rows(q); return nil }))
						if !bytes.Equal(before, want) {
							t.Fatal("transition did not receive the verified and conservatively sealed baseline")
						}

						dbPath := filepath.Join(target.ConfigDir, catalogueName)
						dbBytes, e := os.ReadFile(dbPath)
						catMust(t, e)
						final := filepath.Join(target.MediaDir, "Example", testFinalName)
						oldInfo, e := os.Stat(final)
						catMust(t, e)
						validate := func(ctx context.Context, q catalogueQuery) error {
							if e := validateCatalogueStructure(ctx, q, archiveID, false, true, next, digest); e != nil {
								return e
							}
							if !bytes.Equal(before, rows(q)) {
								return errUpgradeSchema
							}
							var label string
							if e := q.QueryRowContext(ctx, `SELECT label FROM future_metadata WHERE podcast_id=?`, published).Scan(&label); e != nil || label != "retained" {
								return errUpgradeSchema
							}
							return nil
						}
						bad := func(tx *sql.Tx) error {
							if e := change(tx); e != nil {
								return e
							}
							_, e := tx.Exec(`DELETE FROM rss_grants`)
							return e
						}
						if e := commitCatalogueTransition(ctx, r, next, nil, bad, validate); !errors.Is(e, errUpgradeSchema) {
							t.Fatalf("destructive transition: %v", e)
						}
						assertUpgradeBytes(t, dbPath, dbBytes)
						catMust(t, r.catalogue.fullIntegrity(ctx))
						upgradeBackup := filepath.Join(target.ConfigDir, "backups", fmt.Sprintf("catalogue-v%d-to-v%d", catalogueVersion, next), catalogueName)
						assertUpgradeBytes(t, upgradeBackup, dbBytes)
						if reject {
							return errUpgradeSchema
						}
						catMust(t, commitCatalogueTransition(ctx, r, next, nil, change, validate))
						assertUpgradeBytes(t, upgradeBackup, dbBytes)
						now, e := os.Stat(final)
						catMust(t, e)
						if !os.SameFile(oldInfo, now) {
							t.Fatal("transition replaced media")
						}
						return nil
					}
					e := restoreArchiveWithTransition(ctx, target, backup, archiveRestoreOptions{logical: logical}, nil, transition)
					if !called {
						t.Fatalf("transition not reached: %v", e)
					}
					if reject {
						if !errors.Is(e, errUpgradeSchema) {
							t.Fatal(e)
						}
						assertUpgradeBytes(t, filepath.Join(target.ConfigDir, restoreMarker), []byte(archiveID))
					} else {
						catMust(t, e)
						if _, e = os.Lstat(filepath.Join(target.ConfigDir, restoreMarker)); !os.IsNotExist(e) {
							t.Fatal("successful restore marker remains")
						}
						q, e := sql.Open("sqlite", "file:"+filepath.Join(target.ConfigDir, catalogueName)+"?mode=ro")
						catMust(t, e)
						defer q.Close()
						catMust(t, validateCatalogueStructure(ctx, q, archiveID, false, true, next, digest))
						if !bytes.Equal(want, rows(q)) {
							t.Fatal("forward restore changed baseline rows beyond normal restore policy")
						}
						var pending int
						catMust(t, q.QueryRowContext(ctx, `SELECT count(*) FROM rss_grants WHERE restore_pending=1`).Scan(&pending))
						if pending != 2 {
							t.Fatal("grants not held")
						}
					}
					if rr, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false); e == nil {
						rr.Close()
						t.Fatal("current executable admitted held or unknown schema")
					}
					if e := restoreArchiveMode(ctx, target, backup, false, logical); !errors.Is(e, errOccupied) {
						t.Fatalf("restore overwrote destination: %v", e)
					}
					final := filepath.Join(target.MediaDir, "Example", testFinalName)
					stage := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, in.stage)
					assertUpgradeBytes(t, final, data)
					assertUpgradeBytes(t, stage, data)
					a, e := os.Stat(final)
					catMust(t, e)
					b, e := os.Stat(stage)
					catMust(t, e)
					if !os.SameFile(a, b) {
						t.Fatal("interrupted alias lost")
					}
					for path, hash := range map[string]string{fixture.Audio: fixture.AudioHash, fixture.Artwork: fixture.ArtworkHash, fixture.Protected: catalogueDigest(mustReadForward(t, filepath.Join(media, fixture.Protected)))} {
						if catalogueDigest(mustReadForward(t, filepath.Join(target.MediaDir, path))) != hash {
							t.Fatal("original or artwork changed")
						}
					}
					assertUpgradeBytes(t, filepath.Join(backup, backupManifestName), manifest)
					assertUpgradeBytes(t, filepath.Join(backup, logicalExportName), original.Bytes())
				})
			}
		})
	}
}

func mustReadForward(t *testing.T, path string) []byte {
	t.Helper()
	b, e := os.ReadFile(path)
	catMust(t, e)
	return b
}
