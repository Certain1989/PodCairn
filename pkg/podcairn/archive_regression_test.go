package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func TestSubscriptionFirstSnapshotRollback(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	marker := "privatefixturetoken"
	rss := `<rss version="2.0"><channel><title>` + marker + `</title><item><guid>sample</guid><title>Episode</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/media?token=` + marker + `" length="10" type="audio/mpeg"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(rss))}, nil
	})
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`CREATE TRIGGER fail_first_snapshot BEFORE INSERT ON accepted_items BEGIN SELECT RAISE(ABORT,'fixture'); END`)
		return e
	}))
	if id, e := createCatalogueSubscription(ctx, r, client, "https://example.invalid/feed"); e == nil || id != "" {
		t.Fatal("partial subscription accepted")
	}
	catalogueCount(t, r.catalogue, "podcasts", 0)
	catalogueCount(t, r.catalogue, "accepted_items", 0)
	catalogueCount(t, r.catalogue, "private_locators", 0)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DROP TRIGGER fail_first_snapshot`); return e }))
	catMust(t, r.Close())
	rest, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer rest.Close()
	catalogueCount(t, rest.catalogue, "podcasts", 0)
	id, e := createCatalogueSubscription(ctx, rest, client, "https://example.invalid/feed")
	catMust(t, e)
	catalogueCount(t, rest.catalogue, "podcasts", 1)
	catalogueCount(t, rest.catalogue, "accepted_items", 1)
	summary, e := summarizeCatalogue(ctx, rest.catalogue, id, true)
	catMust(t, e)
	if strings.Contains(publicMeta(summary.meta).Title, marker) {
		t.Fatal("known enclosure token leaked")
	}
	var unknown int
	catMust(t, rest.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT count(*) FROM folder_claims WHERE reason='unknown'`).Scan(&unknown)
	}))
	if unknown != 1 {
		t.Fatal("precommit directory not reserved")
	}
	entries, e := os.ReadDir(media)
	catMust(t, e)
	for _, v := range entries {
		if strings.Contains(v.Name(), marker) {
			t.Fatal("folder leaked known token")
		}
	}
}

func TestPublicationFolderHoldBeforeLink(t *testing.T) {
	for _, scenario := range []string{"alias", "persisted-hold", "wrong-type"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			switch scenario {
			case "alias":
				catMust(t, os.Mkdir(filepath.Join(media, "EXAMPLE"), 0750))
			case "persisted-hold":
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE podcasts SET held_reason='manual-hold'`); return e }))
			case "wrong-type":
				catMust(t, os.Rename(filepath.Join(media, "Example"), filepath.Join(media, "saved")))
				catMust(t, os.WriteFile(filepath.Join(media, "Example"), []byte("foreign"), 0600))
			}
			catMust(t, r.Close())
			for range 2 {
				rest, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, rest))
				phase, h := acquisitionState(t, rest)
				if phase != "held" || h != "" {
					t.Fatal("ambiguous folder published")
				}
				v, e := loadAcquisitionIntent(ctx, rest.catalogue, id)
				catMust(t, e)
				got, e := os.ReadFile(filepath.Join(media, archivePrivate, archiveStaging, v.stage))
				catMust(t, e)
				if !bytes.Equal(got, data) {
					t.Fatal("stage mutated")
				}
				if _, e = os.Stat(filepath.Join(media, "Example", testFinalName)); e == nil {
					t.Fatal("final exists")
				}
				catMust(t, rest.Close())
			}
		})
	}
}
func TestConflictHistoryRespectsIdentityNamespace(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("https://example.invalid/shared", "A", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/shared")
	b := a
	b.Title = "B"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a, b)))
	x := a
	x.GUID = "distinct"
	y := a
	y.GUID = ""
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(x, y)))
	var guid, locator int
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT coalesce(sum(guid='distinct'),0),coalesce(sum(identity_kind='guidless'),0) FROM episodes`).Scan(&guid, &locator)
	}))
	if guid != 1 || locator != 1 {
		t.Fatal("typed identities suppressed")
	}
}
func TestDeviceLedgerIndependentCapacity(t *testing.T) {
	var l diskLedger
	media := func() (int64, int64, error) { return 20 << 30, 40 << 30, nil }
	config := func() (int64, int64, error) { return 4 << 30, 8 << 30, nil }
	free, e := l.reserveDevice(100, media, 6<<30)
	catMust(t, e)
	defer free()
	freeConfig, e := l.reserveDevice(200, config, 64<<20)
	catMust(t, e)
	defer freeConfig()
	if release, e := l.reserveDevice(100, config, 64<<20); e == nil {
		release()
		t.Fatal("shared device exceeded floor")
	}
	freeConfig()
	freeConfig()
	if len(l.reserved) != 1 {
		t.Fatal("release was not idempotent")
	}
}
func TestUnknownStagingReportedAcrossRestarts(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	file := filepath.Join(media, archivePrivate, archiveStaging, "unowned-fixture")
	catMust(t, os.WriteFile(file, []byte("preserve"), 0600))
	catMust(t, r.Close())
	for range 2 {
		rest, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		catalogueCount(t, rest.catalogue, "staging_holds", 1)
		catalogueCount(t, rest.catalogue, "intents", 0)
		body, e := os.ReadFile(file)
		catMust(t, e)
		if string(body) != "preserve" {
			t.Fatal("unknown staging changed")
		}
		w := httptest.NewRecorder()
		(&App{Roots: rest}).handleHealthz(w, httptest.NewRequest("GET", "/healthz", nil))
		if !strings.Contains(w.Body.String(), `"unknown_staging":1`) || strings.Contains(w.Body.String(), filepath.Base(file)) {
			t.Fatal("unknown staging not safely reported")
		}
		catMust(t, rest.Close())
	}
}
func TestPoisonedCatalogueSignalsSupervisor(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	r.catalogue.mu.Lock()
	r.catalogue.poison()
	r.catalogue.mu.Unlock()
	select {
	case <-r.catalogue.poisoned:
	default:
		t.Fatal("supervisor not notified")
	}
	if e := r.catalogue.read(ctx, func(*sql.Conn) error { t.Fatal("poisoned read"); return nil }); !errors.Is(e, errCatalogueUncertain) {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	(&App{Roots: r}).handleHealthz(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "recovery required") {
		t.Fatal("readiness did not signal recovery")
	}
}

// Whatever ends last can still leave a save uncertain. That is no normal end.
func TestLateUncertainSaveIsReported(t *testing.T) {
	for _, c := range []struct {
		before error
		phase  string
	}{{nil, servePhase}, {errUnsafePath, servePhase}, {startupError("listing the media folder", errUnsafePath), "listing the media folder"}} {
		r, _, _ := syntheticArchive(t)
		r.catalogue.poison()
		result := c.before
		closeArchive(r, &result)
		var failure *startupFailure
		if !uncertainSave(result) || !errors.As(result, &failure) || failure.phase != c.phase || !strings.Contains(StartupDiagnostic(result), "not certain") || !strings.Contains(OfflineDiagnostic(result), "not certain") {
			t.Error(c.phase, result)
		}
		r, _, _ = syntheticArchive(t)
		result = c.before
		closeArchive(r, &result)
		if result != c.before {
			t.Error(result)
		}
	}
}

func nativeBackupFixture(t *testing.T, reference string) (Config, string) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	if reference != "" {
		if reference == "internal" {
			reference = filepath.Join(config, "auth-hash")
		}
		catMust(t, os.WriteFile(reference, []byte("argon2id-v1:"+strings.Repeat("1", 32)+":"+strings.Repeat("2", 64)+"\n"), 0600))
		cfg.ManagementMode = "basic"
		cfg.AuthUser = "fixture"
		cfg.AuthHashFile = reference
		cfg.PublicOrigin = "https://example.invalid"
		cfg.TrustedProxyIP = "127.0.0.1"
		cfg.ListenAddr = "127.0.0.1:8080"
	}
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	return cfg, backup
}
func emptyRestoreTargets(t *testing.T, cfg Config) Config {
	t.Helper()
	base := t.TempDir()
	oldConfig := cfg.ConfigDir
	cfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
	for _, ref := range []*string{&cfg.AuthHashFile, &cfg.TLSCertFile, &cfg.TLSKeyFile} {
		if *ref != "" && pathWithin(oldConfig, *ref) {
			rel, e := filepath.Rel(oldConfig, *ref)
			catMust(t, e)
			*ref = filepath.Join(cfg.ConfigDir, rel)
		}
	}
	cfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), cfg.MediaPermissionProfile)
	return cfg
}
func assertEmptyRestoreTargets(t *testing.T, cfg Config) {
	t.Helper()
	for _, p := range []string{cfg.ConfigDir, cfg.MediaDir} {
		entries, e := os.ReadDir(p)
		catMust(t, e)
		if len(entries) != 0 {
			t.Fatal("preflight failure wrote target")
		}
	}
}
func TestBackupMissingExternalReferenceRefused(t *testing.T) {
	ctx := t.Context()
	cfg, backup := nativeBackupFixture(t, filepath.Join(t.TempDir(), "external-hash"))
	catMust(t, os.Remove(cfg.AuthHashFile))
	cfg = emptyRestoreTargets(t, cfg)
	if restoreArchive(ctx, cfg, backup, false) == nil {
		t.Fatal("missing reference accepted")
	}
	assertEmptyRestoreTargets(t, cfg)
}
func TestBackupInternalReferenceRebased(t *testing.T) {
	ctx := t.Context()
	cfg, backup := nativeBackupFixture(t, "internal")
	catMust(t, os.Remove(cfg.AuthHashFile))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		r, settings, e := openConfiguredArchive(ctx, target, false)
		catMust(t, e)
		if settings.AuthHashFile != filepath.Join(target.ConfigDir, "auth-hash") {
			t.Fatal("reference not rebound to verified private config copy")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.Close())
	}
}
func TestBackupTamperedLogicalPreflight(t *testing.T) {
	ctx := t.Context()
	cfg, backup := nativeBackupFixture(t, "")
	f, e := os.OpenFile(filepath.Join(backup, logicalExportName), os.O_APPEND|os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.WriteString("tampered\n")
	catMust(t, e)
	catMust(t, f.Close())
	target := emptyRestoreTargets(t, cfg)
	if restoreArchive(ctx, target, backup, false) == nil {
		t.Fatal("tampered logical accepted")
	}
	assertEmptyRestoreTargets(t, target)
}
func TestBackupRestoreSpaceAdmission(t *testing.T) {
	ctx := t.Context()
	cfg, backup := nativeBackupFixture(t, "")
	target := emptyRestoreTargets(t, cfg)
	d, e := openAbsoluteDir(target.ConfigDir)
	catMust(t, e)
	defer d.Close()
	avail, total, e := availableDisk(d)
	catMust(t, e)
	n := avail - sharedDisk.policy.floor(total) - (16 << 20)
	if n <= 0 {
		t.Skip("fixture lacks space to simulate reservation")
	}
	release, e := reserveSharedDisk(d, n)
	catMust(t, e)
	defer release()
	if e = restoreArchive(ctx, target, backup, false); !errors.Is(e, errBudget) {
		t.Fatalf("expected space admission failure: %v", e)
	}
	assertEmptyRestoreTargets(t, target)
	dest := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	if e = backupArchive(ctx, cfg, dest, false); !errors.Is(e, errBudget) {
		t.Fatalf("backup space admission: %v", e)
	}
	entries, e := os.ReadDir(dest)
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("backup wrote despite failed admission")
	}
}
func TestNativeRestorePreservesPreparedAliasAndHolds(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	stop := errors.New("fixture interruption")
	if e := finishAcquisition(ctx, r, id, func(step string) error {
		if step == "after-link" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	target := emptyRestoreTargets(t, cfg)
	catMust(t, restoreArchive(ctx, target, backup, false))
	for range 2 {
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		after, e := loadAcquisitionIntent(ctx, rest.catalogue, id)
		catMust(t, e)
		if after.stageID != v.stageID || after.hold != "restored-identity-unverified" {
			t.Fatal("physical identity rebound or hold lost")
		}
		final := filepath.Join(target.MediaDir, "Example", testFinalName)
		stage := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, v.stage)
		a, e := os.Stat(final)
		catMust(t, e)
		b, e := os.Stat(stage)
		catMust(t, e)
		if !os.SameFile(a, b) {
			t.Fatal("restored alias lost")
		}
		actual, e := os.ReadFile(final)
		catMust(t, e)
		if !bytes.Equal(actual, data) {
			t.Fatal("restored bytes changed")
		}
		catMust(t, rest.Close())
	}
}

func TestInterruptedNativeRestoreKeepsMarker(t *testing.T) {
	ctx := t.Context()
	cfg, backup := nativeBackupFixture(t, "")
	for _, step := range []string{"restore-marker", "restore-copy-config", "restore-copy-media", "restore-validated"} {
		t.Run(step, func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			stop := errors.New("synthetic stop")
			if e := restoreArchiveWithFault(ctx, target, backup, false, false, func(s string) error {
				if s == step {
					return stop
				}
				return nil
			}); !errors.Is(e, stop) {
				t.Fatal(e)
			}
			if _, e := os.Stat(filepath.Join(target.ConfigDir, restoreMarker)); e != nil {
				t.Fatal("missing pending marker", e)
			}
			for range 2 {
				r, _, e := openConfiguredArchive(ctx, target, false)
				if e == nil {
					r.Close()
					t.Fatal("partial restore started")
				}
				if e = restoreArchive(ctx, target, backup, false); e == nil {
					t.Fatal("partial targets overwritten")
				}
			}
		})
	}
}
func TestRestoreNativeAcquiredMedia(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour, budgets: defaultResourceBudgets()}
	raw := nativeIngestFixture(t, r, media, 1)
	catMust(t, runIngestBoundary(ctx, r, raw, nil))
	var id, name, digest string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT e.episode_id,p.exact_name,e.final_sha256 FROM episodes e JOIN path_claims p ON e.episode_id=p.episode_id WHERE e.phase='archived'`).Scan(&id, &name, &digest)
	}))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		target.budgets.EpisodeMiB = 1
		target.budgets.FeedItems = 1
		target.preferenceOverrides = preferenceValues{"ACQUISITION_MAX_EPISODE_MIB": "1", "FEED_MAX_ITEMS": "1"}
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, effective, e := openConfiguredArchive(ctx, target, false)
		catMust(t, e)
		if effective.budgets != target.budgets {
			t.Fatal("restore replaced deployment resource budgets")
		}
		var newID, newName, newDigest string
		catMust(t, rest.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT e.episode_id,p.exact_name,e.final_sha256 FROM episodes e JOIN path_claims p ON e.episode_id=p.episode_id WHERE e.phase='archived'`).Scan(&newID, &newName, &newDigest)
		}))
		data, e := os.ReadFile(filepath.Join(target.MediaDir, "Example", name))
		catMust(t, e)
		if newID != id || newName != name || newDigest != digest || catalogueDigest(data) != digest {
			t.Fatal("acquired identity or content changed")
		}
		catMust(t, rest.Close())
	}
}

func TestFeedFailedTransactionKeepsAcceptedSnapshot(t *testing.T) {
	for _, mode := range []string{"full", "journal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			old := sampleItem("original", "Original", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/old.mp3")
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(old)))
			journal := filepath.Join(config, catalogueName+"-journal")
			scope := testCatalogueFeedScope(1)
			scope.validators.ETag = "uncommitted"
			next := sampleItem("new", "New", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/new.mp3")
			err := commitCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(next), func(tx *sql.Tx) error {
				if mode == "full" {
					var pages int
					if e := tx.QueryRow("PRAGMA page_count").Scan(&pages); e != nil {
						return e
					}
					if _, e := tx.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages)); e != nil {
						return e
					}
					_, e := tx.Exec("UPDATE podcasts SET description=hex(zeroblob(1048576))")
					return e
				}
				if _, e := tx.Exec("UPDATE podcasts SET title='Uncommitted'"); e != nil {
					return e
				}
				if e := os.Rename(journal, journal+".saved"); e != nil {
					return e
				}
				return os.Mkdir(journal, 0700)
			})
			if !errors.Is(err, errCatalogueUncertain) {
				t.Fatalf("transaction not held: %v", err)
			}
			if mode == "full" {
				var se *sqlite.Error
				if !errors.As(err, &se) || se.Code()&255 != 13 {
					t.Fatalf("expected FULL: %v", err)
				}
			}
			if e := acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, scope, FeedValidators{ETag: "uncommitted"}); !errors.Is(e, errCatalogueUncertain) {
				t.Fatalf("poisoned 304: %v", e)
			}
			catMust(t, r.Close())
			var c *catalogue
			if mode == "full" {
				rest, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				defer rest.Close()
				c = rest.catalogue
			} else {
				// A foreign journal name fails closed. Do not attempt a replay
				// of an intentionally interrupted/tampered journal.
				for range 2 {
					if rest, e := acquireArchiveRoots(ctx, config, media, false); e == nil {
						rest.Close()
						t.Fatal("unsafe journal opened")
					}
				}
				if _, e := os.Stat(journal + ".saved"); e != nil {
					t.Fatal(e)
				}
				return
			}
			catalogueCount(t, c, "accepted_items", 1)
			var p feedControl
			catMust(t, c.read(ctx, func(conn *sql.Conn) error { var e error; p, e = loadFeedControl(ctx, conn, testPodcastID); return e }))
			if p.generation != 1 || p.etag != "synthetic-etag" {
				t.Fatal("uncommitted validator or generation survived")
			}
			if e := acceptCatalogueNotModified(ctx, c, testPodcastID, scope, FeedValidators{ETag: "uncommitted"}); !errors.Is(e, ErrFeedNotModified) {
				t.Fatalf("uncommitted 304: %v", e)
			}
			catMust(t, acceptCatalogueNotModified(ctx, c, testPodcastID, testCatalogueFeedScope(1), FeedValidators{ETag: "synthetic-etag"}))
		})
	}
}

// An orderly EOF from the peer after cancellation must not authorize an
// incomplete body even if the underlying transport reports no other error.
func TestCancelledBodyEOFIsNotCompletion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := &boundedBody{ReadCloser: io.NopCloser(strings.NewReader("")), ctx: ctx, cancel: cancel, remaining: 1024, idle: time.Second}
	defer b.Close()
	if _, e := readBounded(b, 1024); !errors.Is(e, errBodyRead) {
		t.Fatalf("cancelled body accepted: %v", e)
	}
}
