package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompanionVerificationAndRecovery(t *testing.T) {
	ctx := context.Background()
	r, _ := companionPendingFixture(t, `<description>Original publisher note</description>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	var asset, baseline string
	var original []byte
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,body,sha256 FROM companion_assets WHERE kind='notes'`).Scan(&asset, &original, &baseline)
	}))
	status := func() archiveStatus {
		var a archiveStatus
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var e error
			a, e = readArchiveStatus(ctx, q, testPodcastID, time.Now(), false)
			return e
		}))
		return a
	}
	a := status()
	if a.CompanionUnchecked != 1 || a.Health == "Healthy" {
		t.Fatal("unchecked companion claimed verified", a)
	}
	report, e := verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.CompanionsObserved != 1 || report.CompanionsDamaged != 0 || status().CompanionVerified != 1 {
		t.Fatal(report, status())
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	if doc := g.feed(t, testPodcastID, cred, 1); doc.Channel.Items[0].Description != "Original publisher note" {
		t.Fatal("initial RSS note missing")
	}
	change := func(b []byte) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_assets SET body=? WHERE asset_id=?`, b, asset)
			return e
		}))
	}
	change([]byte("Altered publisher note!"))
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	a = status()
	if report.CompanionsDamaged != 1 || report.Status != "degraded" || a.CompanionIncomplete != 1 || a.CompanionDamaged != 1 || a.Health != "Degraded" {
		t.Fatal(report, a)
	}
	if r.catalogue.fullIntegrity(ctx) == nil {
		t.Fatal("corruption not detected by full integrity")
	}
	if doc := g.feed(t, testPodcastID, cred, 1); doc.Channel.Items[0].Description != "" {
		t.Fatal("damaged note survived cached RSS proof")
	}
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+asset, cred, nil, nil)
	if code != 404 {
		t.Fatal("damaged asset served", code)
	}
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	mediaPath := filepath.Join(anchorDir(r.media), v.folder, v.name)
	repairBytes(t, mediaPath, raw)
	catMust(t, os.Remove(mediaPath))
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.Status != "degraded" || report.Coverage != "complete" || report.AudioOutcomes["missing"] != 1 || report.CompanionOutcomes["mismatch"] != 1 || report.Observed != 1 || report.CompanionsObserved != 1 {
		t.Fatalf("mixed defect report: %+v", report)
	}
	repairAbsent(t, mediaPath)
	// Restore only the disposable fixture, never as part of verification.
	catMust(t, os.WriteFile(mediaPath, raw, 0640))
	change(original)
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	a = status()
	if report.Status != "complete" || report.Coverage != "complete" || report.AudioOutcomes["verified"] != 1 || report.CompanionOutcomes["verified"] != 1 || report.CompanionsDamaged != 0 || a.CompanionVerified != 1 || a.CompanionIncomplete != 0 {
		t.Fatal(report, a)
	}
	var retained string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT sha256 FROM companion_assets WHERE asset_id=?`, asset).Scan(&retained)
	}))
	if retained != baseline {
		t.Fatal("baseline changed")
	}
	if doc := g.feed(t, testPodcastID, cred, 1); doc.Channel.Items[0].Description != "Original publisher note" {
		t.Fatal("exact restoration not visible")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestScheduledCompanionVerificationWithoutAudio(t *testing.T) {
	ctx := context.Background()
	r, _ := companionPendingFixture(t, `<description>Original publisher note</description>`)
	now := time.Now()
	catMust(t, scheduledVerification(ctx, r, 24*time.Hour, now, verificationPassBytes, func() bool { return false }))
	catalogueCount(t, r.catalogue, "companion_verifications", 1)
	var hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT baseline_sha256 FROM companion_verifications WHERE status='verified'`).Scan(&hash)
	}))
	if hash != catalogueDigest([]byte("Original publisher note")) {
		t.Fatal("wrong companion baseline")
	}
}

func TestV4CompanionVerificationMigration(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchiveVersion(t, 4)
	seedCatalogue(t, r.catalogue)
	body := []byte("Original synthetic note")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return recordCompanion(ctx, tx, newCompanionBatch(), testPodcastID, "", 0, 0, "https://example.invalid/feed", companionDeclaration{Kind: "notes", MIME: "text/plain"}, "", body)
	}))
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, e)
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, upgradeLockedCatalogue(ctx, r))
	if r.catalogue.version != catalogueVersion {
		t.Fatal("upgrade did not finish")
	}
	assertUpgradeBytes(t, filepath.Join(config, "backups", catalogueUpgradeBackupV5, catalogueName), before)
	catalogueCount(t, r.catalogue, "companion_assets", 1)
	catalogueCount(t, r.catalogue, "companion_verifications", 0)
	report, e := verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.CompanionsObserved != 1 || report.CompanionsDamaged != 0 {
		t.Fatal(report)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
