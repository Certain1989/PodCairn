package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompactWitnessOmissionRecovery(t *testing.T) {
	for _, compact := range []bool{false, true} {
		for _, variant := range []string{"complete", "partial", "length-conflict", "date-conflict", "title-conflict"} {
			t.Run(fmt.Sprintf("compact=%t/%s", compact, variant), func(t *testing.T) {
				ctx := t.Context()
				r, _, _ := syntheticArchive(t)
				seedCatalogue(t, r.catalogue)
				a := sampleItem("synthetic-omission", "Original title", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a")
				a.Enclosure.Length = "100"
				first, b := a, a
				b.Title = ""
				b.PubDate = ""
				b.Enclosure.Length = ""
				switch variant {
				case "partial":
					first.PubDate = ""
				case "length-conflict":
					b.Enclosure.Length = "101"
				case "date-conflict":
					b.PubDate = "Tue, 06 Jan 2026 00:00:00 GMT"
				case "title-conflict":
					b.Title = "Different title"
				}
				for _, item := range []RSSItem{first, b} {
					catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
						if compact {
							return insertFeedObservationBounded(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item, 0, 0)
						}
						return insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item)
					}))
				}
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
				var n int
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, "SELECT count(*) FROM episodes WHERE guid=?", a.GUID).Scan(&n)
				}))
				want := 0
				if variant == "complete" || variant == "partial" {
					want = 1
				}
				if n != want {
					t.Fatalf("allocated %d, want %d", n, want)
				}
			})
		}
	}
}

func TestCapacityLimitedConflictRecovery(t *testing.T) {
	ctx := context.WithValue(t.Context(), compactIdentityLimitKey{}, maxCompactIdentities)
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 4)
	item := func(i int) RSSItem {
		v := sampleItem(fmt.Sprintf("sample-%d", i), fmt.Sprintf("Episode %d", i), "Mon, 05 Jan 2026 00:00:00 GMT", fmt.Sprintf("https://example.invalid/media/%d", i))
		v.Enclosure.Length = fmt.Sprint(len(raw))
		return v
	}
	a, b, c, d := item(0), item(1), item(2), item(3)
	conflict := b
	conflict.PubDate, conflict.Title, conflict.Enclosure.URL = "Tue, 06 Jan 2026 00:00:00 GMT", "Another recording", "https://example.invalid/other"
	x := sampleItem("synthetic-unallocated", "First", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/x")
	y, z := x, x
	y.Title = "Second"
	z.Title = "Third"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, v := range []RSSItem{x, y} {
			if e := insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", v); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`UPDATE episodes SET phase='skipped' WHERE guid=?`, c.GUID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE guid=?`, d.GUID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET locator_history_unknown=1 WHERE guid IN (?,?,?)`, b.GUID, c.GUID, d.GUID); e != nil {
			return e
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
	scope.validators.ETag = "rejected-validator"
	check := func(guid string) (code, phase, description string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce(error_code,''),phase,description FROM episodes WHERE guid=?`, guid).Scan(&code, &phase, &description)
		}))
		return
	}
	_, _, originalDescription := check(b.GUID)
	if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(x, z, a, conflict, c, d)); !errors.Is(e, errIdentityCapacity) {
		t.Fatal(e)
	}
	if code, _, _ := check(b.GUID); code != "identity-conflict" {
		t.Fatal(code)
	}
	catalogueCount(t, r.catalogue, "locator_revalidations", 0)
	b.Description = "unaccepted descriptive change"
	for range 2 {
		if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(x, z, a, b, c, d)); !errors.Is(e, errIdentityCapacity) {
			t.Fatal(e)
		}
	}
	if code, phase, desc := check(b.GUID); code != "" || phase != "pending" || desc != originalDescription {
		t.Fatalf("incorrect resolved state: %q %q %q", code, phase, desc)
	}
	if code, phase, _ := check(c.GUID); code != "" || phase != "skipped" {
		t.Fatalf("skip changed: %q %q", code, phase)
	}
	catalogueCount(t, r.catalogue, "capacity_revalidations", 2)
	catalogueCount(t, r.catalogue, "locator_revalidations", 1)
	var unknown bool
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT locator_history_unknown FROM episodes WHERE guid=?`, b.GUID).Scan(&unknown)
	}))
	if !unknown {
		t.Fatal("historical locator restriction erased")
	}
	var restricted bool
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		restricted, e = contextRestricted(ctx, q, testPodcastID)
		return e
	}))
	if !restricted {
		t.Fatal("historical privacy restriction erased")
	}
	catalogueCount(t, r.catalogue, "identity_overflow", maxCompactIdentities)
	catalogueCount(t, r.catalogue, "episodes", 4)
	after := control()
	if after.hash != before.hash || after.next != before.next || after.generation != before.generation || after.etag != before.etag {
		t.Fatal("accepted snapshot changed")
	}
	// A held media candidate must not bypass the ordinary physical preflight,
	// but its unchanged accepted locator can compose both current proofs.
	var mediaID string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid=?`, d.GUID).Scan(&mediaID)
	}))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	rotated := d
	rotated.Enclosure.URL = "https://example.invalid/rotated"
	if e := requalifyCapacityLimited(ctx, r, schedulerJob{podcastID: testPodcastID, episode: mediaID}, scope, feedWith(x, z, a, b, c, rotated)); !errors.Is(e, errAcquisitionHeld) {
		t.Fatalf("rotated locator granted authority: %v", e)
	}
	if code, phase, _ := check(d.GUID); code != "unqualified-media" || phase != "held" {
		t.Fatalf("negative control changed media hold: %q %q", code, phase)
	}
	catalogueCount(t, r.catalogue, "capacity_revalidations", 2)
	_, _, mediaDescription := check(d.GUID)
	d.Description = "unaccepted media description"
	var response bytes.Buffer
	response.WriteString("<rss><channel><title>Example</title>")
	for _, v := range []RSSItem{x, z, a, b, c, d} {
		fmt.Fprintf(&response, `<item><guid>%s</guid><title>%s</title><description>%s</description><pubDate>%s</pubDate><enclosure url="%s" length="%s" type="%s"/></item>`, v.GUID, v.Title, v.Description, v.PubDate, v.Enclosure.URL, v.Enclosure.Length, v.Enclosure.Type)
	}
	response.WriteString("</channel></rss>")
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != "" {
			t.Fatal("conditional capacity requalification")
		}
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(response.Len()), Header: http.Header{"Content-Type": {"application/rss+xml"}}, Body: io.NopCloser(bytes.NewReader(response.Bytes()))}, nil
	})
	if e := refreshCatalogue(ctx, r, client, testPodcastID, nil); !errors.Is(e, errIdentityCapacity) {
		t.Fatalf("capacity snapshot unexpectedly accepted: %v", e)
	}
	if code, phase, description := check(d.GUID); code != "" || phase != "pending" || description != mediaDescription {
		t.Fatalf("media not requalified: %q %q %q", code, phase, description)
	}
	catalogueCount(t, r.catalogue, "capacity_revalidations", 3)
	catalogueCount(t, r.catalogue, "locator_revalidations", 2)
	if after = control(); after.hash != before.hash || after.generation != before.generation || after.etag != before.etag {
		t.Fatal("requalification accepted rejected snapshot")
	}
	for _, want := range []RSSItem{a, b, d} {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		if j.ep.EnclosureURL != want.Enclosure.URL {
			t.Fatal("wrong authority")
		}
		catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	}
	if _, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal(e)
	}
	repairBytes(t, filepath.Join(media, "Example", "retained.mp3"), []byte("retained bytes"))
}

func TestUnreadableOwnedStageScopedRecovery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root process")
	}
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 2)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	id, e := beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	catMust(t, e)
	data := syntheticPrepared(t, r, id)
	other, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	otherID, e := beginAcquisition(ctx, r.catalogue, other.id, other.source, other.generation)
	catMust(t, e)
	f, e := createAcquisitionStage(ctx, r, otherID)
	catMust(t, e)
	otherData := []byte("other prepared synthetic bytes")
	_, e = f.Write(otherData)
	catMust(t, e)
	catMust(t, f.Close())
	catMust(t, prepareQualifiedAcquisition(ctx, r, otherID, "other.mp3", catalogueDigest(otherData), mediaForFormat("mp3"), nil))
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	stage := filepath.Join(media, archivePrivate, archiveStaging, v.stage)
	catMust(t, os.Chmod(stage, 0))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	for range 2 {
		catMust(t, recoverAcquisitions(ctx, r))
		repairAbsent(t, filepath.Join(media, "Example", testFinalName))
		repairBytes(t, filepath.Join(media, "Example", "other.mp3"), otherData)
		v, e = loadAcquisitionIntent(ctx, r.catalogue, id)
		catMust(t, e)
		if v.hold != "stage-unreadable" {
			t.Fatal(v.hold)
		}
		catalogueCount(t, r.catalogue, "intents", 1)
		catalogueCount(t, r.catalogue, "staging_holds", 0)
	}
	catMust(t, os.Chmod(stage, 0640))
	catMust(t, recoverAcquisitions(ctx, r))
	repairBytes(t, filepath.Join(media, "Example", testFinalName), data)
	repairBytes(t, filepath.Join(media, "Example", "retained.mp3"), []byte("retained bytes"))
	catalogueCount(t, r.catalogue, "intents", 0)
}

func TestLargeRestoredFileVerificationPasses(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	folder := filepath.Join(media, "Example")
	catMust(t, os.Mkdir(folder, 0750))
	catMust(t, os.Chmod(folder, os.FileMode(r.permissions.dirMode())))
	name := "large-synthetic.mp3"
	path := filepath.Join(folder, name)
	size := verificationPassBytes + 1
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for left := size; left > 0; {
		n := min(int64(len(buf)), left)
		_, e := h.Write(buf[:n])
		catMust(t, e)
		left -= n
	}
	hash := fmt.Sprintf("%x", h.Sum(nil))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE episodes SET phase='archived',format='mp3',final_size=?,final_sha256=?,hash_origin='acquired_final',verification_status='unknown' WHERE episode_id=?`, size, hash, testEpisodeID); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, testPodcastID, name, foldName(name), claimStem(name), testEpisodeID)
		return e
	}))
	state := func() string {
		var status, baseline string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_status,final_sha256 FROM episodes WHERE episode_id=?`, testEpisodeID).Scan(&status, &baseline)
		}))
		if baseline != hash {
			t.Fatal("baseline changed")
		}
		return status
	}
	// Choose a deterministic submillisecond start. The durable start is
	// rounded up, so the next pass cannot begin before its actual interval.
	now := time.Now().UTC().Truncate(time.Millisecond).Add(123456 * time.Nanosecond)
	stored := now.Truncate(time.Millisecond).Add(time.Millisecond)
	due := stored.Add(24 * time.Hour)
	neverYield := func() bool { return false }
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now, verificationPassBytes, neverYield))
	if state() != "missing" {
		t.Fatal(state())
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	catMust(t, e)
	catMust(t, f.Truncate(size))
	catMust(t, f.Close())
	catMust(t, os.Chmod(path, os.FileMode(r.permissions.fileMode(false))))
	var recorded int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started FROM archive`).Scan(&recorded)
	}))
	if recorded != stored.UnixMilli() {
		t.Fatal("verification start was not rounded up", recorded, stored)
	}
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, due.Add(-time.Nanosecond), verificationPassBytes, neverYield))
	if state() != "missing" {
		t.Fatal("verification pass admitted before durable deadline", state())
	}
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, due, verificationPassBytes, neverYield))
	if state() != "verified" {
		t.Fatal(state())
	}
	report, e := verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.Observed != 1 || report.Bytes != size || report.Status != "complete" {
		t.Fatal(report)
	}
	f, e = os.OpenFile(path, os.O_WRONLY, 0640)
	catMust(t, e)
	_, e = f.WriteAt([]byte{1}, size-1)
	catMust(t, e)
	catMust(t, f.Close())
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, due.Add(24*time.Hour), verificationPassBytes, neverYield))
	if state() != "mismatch" {
		t.Fatal(state())
	}
}

func TestCopiedRepairJournalRemainsHeldAfterRestart(t *testing.T) {
	ctx := t.Context()
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved=%t", approved), func(t *testing.T) {
			r, cfg, backup, path, data := missingRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			if approved {
				stop := errors.New("synthetic interruption")
				if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(step string) error {
					if step == "after-repair-approval" {
						return stop
					}
					return nil
				}); !errors.Is(e, stop) {
					t.Fatal(e)
				}
			}
			catMust(t, r.Close())
			cloneBackup := privateTestDir(t, filepath.Join(t.TempDir(), "with-preview"))
			catMust(t, backupArchive(ctx, cfg, cloneBackup, false))
			for _, logical := range []bool{false, true} {
				t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
					target := emptyRestoreTargets(t, cfg)
					catMust(t, restoreArchiveMode(ctx, target, cloneBackup, false, logical))
					rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
					catMust(t, e)
					v, e := loadRepair(ctx, rest.catalogue, p.Transaction)
					catMust(t, e)
					if v.hold != "restored-identity-unverified" {
						t.Fatal(v.hold)
					}
					stage := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, v.stage)
					repairBytes(t, stage, data)
					catMust(t, rest.Close())

					rest, _, e = openStartupArchive(ctx, target, false, false)
					catMust(t, e)
					defer rest.Close()

					for range 2 {
						catMust(t, recoverAcquisitions(ctx, rest))
						catalogueCount(t, rest.catalogue, "intents", 1)
						v2, e := loadRepair(ctx, rest.catalogue, p.Transaction)
						catMust(t, e)
						if v2.hold != v.hold || v2.phase != v.phase || v2.stageID != v.stageID || v2.hash != v.hash || v2.approved != v.approved {
							t.Fatal("copied authority changed")
						}
						repairBytes(t, stage, data)
						repairAbsent(t, filepath.Join(target.MediaDir, "Example", filepath.Base(path)))
						repairBytes(t, filepath.Join(target.MediaDir, "Example", "historical.mp3"), []byte("historical bytes"))
					}
				})
			}
		})
	}
}

func TestCompactCombinedPartialWitnessScope(t *testing.T) {
	for _, compact := range []bool{false, true} {
		for _, complete := range []bool{false, true} {
			t.Run(fmt.Sprintf("compact=%t/complete=%t", compact, complete), func(t *testing.T) {
				ctx := t.Context()
				r, _, _ := syntheticArchive(t)
				seedCatalogue(t, r.catalogue)
				a := sampleItem("synthetic-combined", "Original title", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a")
				b, c, d := a, a, a
				b.PubDate = ""
				if !complete {
					c.Title = ""
				}
				d.Title = ""
				d.PubDate = ""
				d.Enclosure.URL = "https://example.invalid/another"
				for _, item := range []RSSItem{b, c, d} {
					catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
						if compact {
							return insertFeedObservationBounded(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item, 0, 0)
						}
						return insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item)
					}))
				}
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
				var n int
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE guid=?`, a.GUID).Scan(&n)
				}))
				want := 0
				if complete {
					want = 1
				}
				if n != want {
					t.Fatalf("allocated %d, want %d", n, want)
				}
			})
		}
	}
}

func TestCopiedPreviouslyHeldDeletionRestart(t *testing.T) {
	ctx := t.Context()
	r, config, media, id, gen := deletionFixture(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	p, e := loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	// A real temporary obstruction establishes the operational hold.
	foreign := filepath.Join(media, p.folder, "foreign.txt")
	catMust(t, os.WriteFile(foreign, []byte("unowned synthetic bytes"), 0600))
	if done, e := processDeletion(ctx, r, id, nil); done || !errors.Is(e, errAcquisitionHeld) {
		t.Fatal(done, e)
	}
	catMust(t, os.Remove(foreign))
	p.close()
	p, e = loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	defer p.close()
	if p.held != "identity-or-namespace-unverified" {
		t.Fatal(p.held)
	}
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
			rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
			catMust(t, e)
			copied, e := loadDeletionPlan(ctx, rest.catalogue, id)
			catMust(t, e)
			if copied.held != "restored-identity-unverified" || copied.identity != p.identity || copied.generation != p.generation || copied.phase != p.phase {
				t.Fatal("copy restriction or evidence incorrect")
			}
			catMust(t, rest.Close())

			rest, _, e = openStartupArchive(ctx, target, false, false)
			catMust(t, e)
			defer rest.Close()

			if done, e := processDeletion(ctx, rest, id, nil); done || !errors.Is(e, errAcquisitionHeld) {
				t.Fatal(done, e)
			}
			catMust(t, p.each(ctx, true, func(f deletionFile) error {
				original, e := os.ReadFile(filepath.Join(media, p.folder, f.name))
				if e != nil {
					return e
				}
				repairBytes(t, filepath.Join(target.MediaDir, p.folder, f.name), original)
				return nil
			}))
			copied.close()
			catalogueCount(t, rest.catalogue, "deletion_intents", 1)
		})
	}
}
