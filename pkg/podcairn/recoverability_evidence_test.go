package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompactPartialWitnessRecovery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*RSSItem)
		partialFirst bool
		expected     int
	}{
		{"conflicting-title", func(x *RSSItem) { x.Title = "Different title"; x.PubDate = "" }, false, 0},
		{"conflicting-date", func(x *RSSItem) { x.Title = ""; x.PubDate = "Tue, 06 Jan 2026 00:00:00 GMT" }, false, 0},
		{"missing-date", func(x *RSSItem) { x.PubDate = "" }, true, 1},
		{"missing-title", func(x *RSSItem) { x.Title = "" }, true, 1},
		{"missing-both", func(x *RSSItem) { x.Title = ""; x.PubDate = "" }, true, 0},
		{"different-locator", func(x *RSSItem) { x.PubDate = ""; x.Enclosure.URL = "https://example.invalid/other" }, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, _ := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			a := sampleItem("synthetic-compact", "Original title", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a")
			b := a
			tc.change(&b)
			items := []RSSItem{a, b}
			if tc.partialFirst {
				items = []RSSItem{b}
			}
			for _, item := range items {
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return insertFeedObservationBounded(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item, 0, 0)
				}))
			}
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
			var n int
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT count(*) FROM episodes WHERE guid=?", a.GUID).Scan(&n)
			}))
			if n != tc.expected {
				t.Fatalf("allocated %d, want %d", n, tc.expected)
			}
			catalogueCount(t, r.catalogue, "identity_overflow", 1-tc.expected)
		})
	}
}

func TestApprovedRepairRecoversResolvedAlias(t *testing.T) {
	ctx := context.Background()
	r, cfg, backup, path, data := missingRepairFixture(t)
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	stop := errors.New("synthetic interruption")
	e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(step string) error {
		if step == "after-repair-approval" {
			return stop
		}
		return nil
	})
	if !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	alias := filepath.Join(filepath.Dir(path), strings.ToUpper(filepath.Base(path)))
	catMust(t, os.WriteFile(alias, []byte("foreign"), 0640))
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	repairBytes(t, alias, []byte("foreign"))
	repairAbsent(t, path)
	catMust(t, os.Remove(alias))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catMust(t, reconcileJournal(ctx, r, p.Transaction))
	var code, hold string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT coalesce(e.error_code,''),coalesce(i.held_reason,'') FROM episodes e LEFT JOIN intents i ON i.episode_id=e.episode_id WHERE e.episode_id=?", testEpisodeID).Scan(&code, &hold)
	}))
	if code != "" || hold != "" {
		t.Fatalf("after alias removed, episode=%q journal=%q", code, hold)
	}
	repairBytes(t, path, data)
	repairBytes(t, filepath.Join(filepath.Dir(path), "historical.mp3"), []byte("historical bytes"))
	catalogueCount(t, r.catalogue, "path_aliases", 0)
	assertExactHistory(t, r, p.Transaction, data, 1)
}

func TestUpgradeResolvedEmptyAcquisition(t *testing.T) {
	ctx := context.Background()
	cfg, _, _, historical := v2StartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV3))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET current_locator='https://example.invalid/audio',locator_source_generation=0`)
		return e
	}))
	id, e := beginAcquisition(ctx, r.catalogue, testEpisodeID, 0, 0)
	catMust(t, e)
	folder := filepath.Join(cfg.MediaDir, "Example")
	moved := folder + "-temporary"
	catMust(t, os.Rename(folder, moved))
	if e = finishAcquisition(ctx, r, id, nil); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal(e)
	}
	catMust(t, os.Rename(moved, folder))
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
	catMust(t, e)
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "intents", 1)
	catMust(t, r.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.catalogue.version != catalogueVersion {
		t.Fatal("wrong version")
	}
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, "backups", catalogueUpgradeBackupV4, catalogueName), before)
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "intents", 0)
	repairBytes(t, historical, []byte("synthetic archived bytes"))
}

func TestCapacityNeutralIdentitySnapshot(t *testing.T) {
	ctx := context.WithValue(context.Background(), compactIdentityLimitKey{}, maxCompactIdentities)
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("synthetic-resolves", "Original title", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a")
	b := sampleItem("synthetic-conflict", "Title one", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/b")
	b2 := b
	b2.Title = "Title two"
	b3 := b
	b3.Title = "Title three"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := rememberCompactIdentity(ctx, tx, testPodcastID, 0, a, &observationBudget{}, maxCompactIdentities); e != nil {
			return e
		}
		for _, item := range []RSSItem{b, b2} {
			if e := insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item); e != nil {
				return e
			}
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO identity_overflow SELECT ?,printf('%064x',x),printf('%064x',x),'','',0,0,0,1 FROM seq`, maxCompactIdentities-1, testPodcastID)
		return e
	}))
	catalogueCount(t, r.catalogue, "identity_overflow", maxCompactIdentities)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(b, b3, a)))
	catalogueCount(t, r.catalogue, "identity_overflow", maxCompactIdentities)
	var n int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM episodes WHERE guid=?", a.GUID).Scan(&n)
	}))
	if n != 1 {
		t.Fatalf("resolved slot did not release: %d", n)
	}
}

func TestRestoreNeverCreatedAcquisition(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	id := seedAcquisition(t, r, media)
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	if v.stageID.inode != "" || v.rawID.inode != "" || v.final != "" || !upgradeScratchEmpty(r) {
		t.Fatal("unexpected physical evidence")
	}
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		name := "native"
		if logical {
			name = "logical"
		}
		t.Run(name, func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
			for range 2 {
				rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, rest))
				repairBytes(t, filepath.Join(target.MediaDir, "Example", "historical.mp3"), []byte("historical bytes"))
				catalogueCount(t, rest.catalogue, "intents", 0)
				catMust(t, rest.Close())
			}
		})
	}
}

func TestUpgradeResolvedPreparedAcquisition(t *testing.T) {
	for _, step := range []string{"before-link", "after-link", "after-archive-commit"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchiveVersion(t, 3)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			stop := errors.New("synthetic interruption")
			if e := finishAcquisition(ctx, r, id, func(s string) error {
				if s == step {
					return stop
				}
				return nil
			}); !errors.Is(e, stop) {
				t.Fatal(e)
			}
			folder := filepath.Join(media, "Example")
			catMust(t, os.Rename(folder, folder+"-temporary"))
			if e := finishAcquisition(ctx, r, id, nil); !errors.Is(e, errAcquisitionHeld) {
				t.Fatal(e)
			}
			catMust(t, os.Rename(folder+"-temporary", folder))
			// An unrelated unknown staging file must not block migration or replay.
			// It remains reserved and untouched, even during publication cleanup.
			unknown := filepath.Join(media, archivePrivate, archiveStaging, "unknown")
			catMust(t, os.WriteFile(unknown, []byte("unowned"), 0600))
			unknownBefore, e := os.Stat(unknown)
			catMust(t, e)
			before, e := os.ReadFile(filepath.Join(config, catalogueName))
			catMust(t, e)
			catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV4))
			catalogueCount(t, r.catalogue, "intents", 1)
			catalogueCount(t, r.catalogue, "staging_holds", 1)
			assertUpgradeBytes(t, filepath.Join(config, "backups", catalogueUpgradeBackupV4, catalogueName), before)
			catMust(t, recoverAcquisitions(ctx, r))
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "staging_holds", 1)
			repairBytes(t, unknown, []byte("unowned"))
			unknownAfter, e := os.Stat(unknown)
			catMust(t, e)
			if !os.SameFile(unknownBefore, unknownAfter) {
				t.Fatal("unknown staging file replaced")
			}
			catMust(t, os.Remove(unknown))
			catMust(t, recoverAcquisitions(ctx, r))
			catalogueCount(t, r.catalogue, "staging_holds", 0)
			repairBytes(t, filepath.Join(folder, testFinalName), data)
			repairBytes(t, filepath.Join(folder, "historical.mp3"), []byte("historical bytes"))
		})
	}
}

func TestUpgradeResolvedApprovedRepair(t *testing.T) {
	ctx := context.Background()
	r, cfg, backup, path, data := missingRepairFixtureVersion(t, 3)
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	stop := errors.New("synthetic interruption")
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
		if s == "after-repair-approval" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	folder := filepath.Dir(path)
	catMust(t, os.Rename(folder, folder+"-temporary"))
	if e = finishExactRepair(ctx, r, p.Transaction, qualifiedRepairExchange, nil); !errors.Is(e, errRepairHeld) {
		t.Fatal(e)
	}
	catMust(t, os.Rename(folder+"-temporary", folder))
	before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
	catMust(t, e)
	catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV4))
	catalogueCount(t, r.catalogue, "intents", 1)
	repairAbsent(t, path)
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, "backups", catalogueUpgradeBackupV4, catalogueName), before)
	catMust(t, recoverAcquisitions(ctx, r))
	repairBytes(t, path, data)
	assertExactHistory(t, r, p.Transaction, data)
}

func TestUpgradeResolvedApprovedDeletion(t *testing.T) {
	for _, alreadyHeld := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%t", alreadyHeld), func(t *testing.T) {
			ctx := context.Background()
			r, config, media, id, gen := deletionFixtureVersion(t, 3)
			catMust(t, beginDeletion(ctx, r, id, gen, 2))
			p, e := loadDeletionPlan(ctx, r.catalogue, id)
			catMust(t, e)
			foreign := filepath.Join(media, p.folder, "foreign.txt")
			catMust(t, os.WriteFile(foreign, []byte("unowned"), 0600))
			if alreadyHeld {
				done, e := processDeletion(ctx, r, id, nil)
				if done || !errors.Is(e, errAcquisitionHeld) {
					t.Fatal(done, e)
				}
			}
			before, e := os.ReadFile(filepath.Join(config, catalogueName))
			catMust(t, e)
			catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV4))
			assertUpgradeBytes(t, filepath.Join(config, "backups", catalogueUpgradeBackupV4, catalogueName), before)
			catalogueCount(t, r.catalogue, "deletion_intents", 1)
			// Migration preserves the held plan even while the obstruction exists.
			// Neither migration nor reconciliation may remove any file in this state.
			after, e := loadDeletionPlan(ctx, r.catalogue, id)
			catMust(t, e)
			if after.held != "identity-or-namespace-unverified" {
				t.Fatal(after.held)
			}
			done, e := processDeletion(ctx, r, id, nil)
			if done || (!errors.Is(e, errAcquisitionHeld) && !errors.Is(e, errOccupied)) {
				t.Fatal(done, e)
			}
			repairBytes(t, foreign, []byte("unowned"))
			catMust(t, p.each(ctx, true, func(f deletionFile) error { _, e := os.Stat(filepath.Join(media, p.folder, f.name)); return e }))
			p.close()
			after.close()
			catMust(t, os.Remove(foreign))
			done, e = processDeletion(ctx, r, id, nil)
			catMust(t, e)
			if !done {
				t.Fatal("approved deletion did not complete")
			}
			catalogueCount(t, r.catalogue, "deletion_intents", 0)
			catalogueCount(t, r.catalogue, "podcasts", 0)
		})
	}
}

func TestFullIdentityCapacityKnownWork(t *testing.T) {
	ctx := context.WithValue(context.Background(), compactIdentityLimitKey{}, maxCompactIdentities)
	r, config, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 4)
	item := func(i int) RSSItem {
		v := sampleItem(fmt.Sprintf("sample-%d", i), fmt.Sprintf("Episode %d", i), "Mon, 05 Jan 2026 00:00:00 GMT", fmt.Sprintf("https://example.invalid/media/%d", i))
		v.Enclosure.Length = fmt.Sprint(len(raw))
		return v
	}
	a, b, c, d := item(0), item(1), item(2), item(3)
	b.PubDate = "Tue, 06 Jan 2026 00:00:00 GMT"
	c.Enclosure.URL = "https://example.invalid/rotated"
	x := sampleItem("synthetic-new-conflict", "First", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/x")
	y, z := x, x
	y.Title = "Second"
	z.Title = "Third"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, v := range []RSSItem{x, y} {
			if e := insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", v); e != nil {
				return e
			}
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO identity_overflow SELECT ?,printf('%064x',x),printf('%064x',x),'','',0,0,0,1 FROM seq`, maxCompactIdentities, testPodcastID)
		return e
	}))
	control := func() feedControl {
		var p feedControl
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { var e error; p, e = loadFeedControl(ctx, q, testPodcastID); return e }))
		return p
	}
	before := control()
	scope := testCatalogueFeedScope(before.generation)
	scope.validators.ETag = "rejected"
	rejected := feedWith(x, z, a, b, c)
	for range 2 {
		if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, rejected); !errors.Is(e, errIdentityCapacity) {
			t.Fatalf("expected capacity refusal: %v", e)
		}
		catalogueCount(t, r.catalogue, "capacity_revalidations", 1)
	}
	after := control()
	if after.hash != before.hash || after.next != before.next || after.generation != before.generation || after.etag != before.etag {
		t.Fatal("rejected snapshot changed accepted authority")
	}
	catalogueCount(t, r.catalogue, "episodes", 4)
	catalogueCount(t, r.catalogue, "accepted_items", 4)
	catalogueCount(t, r.catalogue, "identity_overflow", maxCompactIdentities)
	if e := acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, scope, FeedValidators{ETag: before.etag}); e == nil {
		t.Fatal("304 bypassed rejected snapshot")
	}
	var hold string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT error_code FROM episodes WHERE guid=?`, b.GUID).Scan(&hold)
	}))
	if hold != "identity-conflict" {
		t.Fatal(hold)
	}
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	for _, v := range []RSSItem{b, c, d} {
		var id string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid=?`, v.GUID).Scan(&id)
		}))
		if _, e = beginAcquisition(ctx, r.catalogue, id, 0, before.generation); e == nil {
			t.Fatalf("unproved episode admitted: %s", v.GUID)
		}
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if j.ep.EnclosureURL != a.Enclosure.URL {
		t.Fatal("wrong authority")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	if _, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatalf("unproved work remains: %v", e)
	}
	// The next full snapshot needs no new reservation and restores normal work.
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(a, item(1), item(2), d)))
	catalogueCount(t, r.catalogue, "feed_capacity_limits", 0)
	catalogueCount(t, r.catalogue, "capacity_revalidations", 0)
	j, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if j.ep.EnclosureURL != item(1).Enclosure.URL {
		t.Fatal("fresh full snapshot did not recover")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	repairBytes(t, filepath.Join(media, "Example", "retained.mp3"), []byte("retained bytes"))
}

func TestManualRequalificationSharesRetryState(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='media-or-name-unqualified' WHERE episode_id=?`, j.id)
		return e
	}))
	job := legacyJob{slug: testPodcastID, episode: j.id, generation: uint64(j.generation), sourceGeneration: uint64(j.source)}
	calls := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 429, Request: req, Header: http.Header{"Retry-After": {"600"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if e = requalifyEpisode(ctx, r, client, job); e == nil {
		t.Fatal("429 accepted")
	}
	for range 3 {
		if e = requalifyEpisode(ctx, r, client, job); !errors.Is(e, errUpstreamDeferred) {
			t.Fatalf("retry: %v", e)
		}
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	if e = nativeRetryGate(ctx, r.catalogue, testPodcastID, "media", time.Now()); !errors.Is(e, errUpstreamDeferred) {
		t.Fatalf("media gate: %v", e)
	}
	if e = requalifyEpisode(ctx, r, client, job); !errors.Is(e, errUpstreamDeferred) || calls != 1 {
		t.Fatalf("restart retry: %v calls=%d", e, calls)
	}
	catalogueCount(t, r.catalogue, "upstream_retry", 2)
}

func TestUpstreamRepairPreviewSharesRetryState(t *testing.T) {
	ctx := context.Background()
	r, cfg, episode, path, raw, final, item := upstreamRepairFixture(t)
	calls := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 503, Request: req, Header: http.Header{"Retry-After": {"600"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	preview := func(c HTTPClient) (repairReport, error) {
		return previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), c, qualifiedRepairExchange, nil)
	}
	if _, e := preview(client); e == nil {
		t.Fatal("503 accepted")
	}
	for range 2 {
		if _, e := preview(client); !errors.Is(e, errUpstreamDeferred) {
			t.Fatalf("retry: %v", e)
		}
	}
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	if e = nativeRetryGate(ctx, r.catalogue, testPodcastID, "feed", time.Now()); !errors.Is(e, errUpstreamDeferred) {
		t.Fatalf("feed gate: %v", e)
	}
	if _, e = preview(client); !errors.Is(e, errUpstreamDeferred) || calls != 1 {
		t.Fatalf("restart retry: %v calls=%d", e, calls)
	}
	repairAbsent(t, path)
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "upstream_retry", 2)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE upstream_retry SET retry_at=?`, time.Now().Add(-time.Minute).Unix())
		return e
	}))
	p, e := preview(repairFixtureClient(t, item.Enclosure.URL, raw))
	catMust(t, e)
	if p.Candidate != catalogueDigest(final) {
		t.Fatal("wrong repair candidate")
	}
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, final)
	catalogueCount(t, r.catalogue, "upstream_retry", 0)
}
