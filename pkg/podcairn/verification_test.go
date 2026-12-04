package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeVerificationObservations(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"verified", "missing", "mismatch", "ambiguous", "unstable", "cancelled", "deferred", "replacement"} {
		t.Run(kind, func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			catMust(t, finishAcquisition(ctx, r, id, nil))
			path := filepath.Join(media, "Example", testFinalName)
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, testEpisodeID)
			catMust(t, e)
			want := kind
			var hook func()
			remaining := maxEpisodeBytes
			runctx, cancel := context.WithCancel(ctx)
			defer cancel()
			switch kind {
			case "missing":
				catMust(t, os.Remove(path))
			case "mismatch":
				b := append([]byte(nil), data...)
				b[0] ^= 1
				catMust(t, os.WriteFile(path, b, 0640))
			case "ambiguous":
				catMust(t, os.Link(path, path+".alias"))
			case "unstable":
				hook = func() { b := append([]byte(nil), data...); b[0] ^= 1; catMust(t, os.WriteFile(path, b, 0640)) }
			case "cancelled":
				hook = cancel
				want = ""
			case "deferred":
				remaining = int64(len(data)) - 1
				want = ""
			case "replacement":
				hook = func() { catMust(t, os.Rename(path, path+".saved")); catMust(t, os.WriteFile(path, data, 0640)) }
				want = "unstable"
			}
			status, _, e := observeVerification(runctx, r.media, v, remaining, hook, r.permissions)
			switch kind {
			case "cancelled":
				if !errors.Is(e, context.Canceled) {
					t.Fatal(e)
				}
			case "deferred":
				if !errors.Is(e, errVerificationDeferred) {
					t.Fatal(e)
				}
			default:
				catMust(t, e)
			}
			if status != want {
				t.Fatalf("got %q want %q", status, want)
			}
			if kind == "verified" || kind == "missing" || kind == "mismatch" || kind == "ambiguous" {
				got, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, testEpisodeID, maxEpisodeBytes)
				catMust(t, e)
				if got != want {
					t.Fatal(got)
				}
				report, e := verifyPodcast(ctx, r, testPodcastID, "")
				catMust(t, e)
				state := "degraded"
				if want == "verified" {
					state = "complete"
				}
				if report.Status != state || report.Coverage != "complete" || report.Observed != 1 || report.AudioOutcomes[want] != 1 {
					t.Fatalf("incorrect archive-wide result: %+v", report)
				}
				report, e = verifyPodcast(ctx, r, testPodcastID, testEpisodeID)
				catMust(t, e)
				if report.Status != want || report.Coverage != "complete" || report.AudioOutcomes[want] != 1 {
					t.Fatalf("incorrect episode result: %+v", report)
				}
				catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
					var hash, origin, obs string
					var checked sql.NullInt64
					if e := c.QueryRowContext(ctx, `SELECT final_sha256,hash_origin,verification_status,checked_at FROM episodes WHERE episode_id=?`, testEpisodeID).Scan(&hash, &origin, &obs, &checked); e != nil {
						return e
					}
					if hash != catalogueDigest(data) || origin != "acquired_final" || obs != want || !checked.Valid {
						t.Fatal("baseline or observation incorrect")
					}
					return nil
				}))
			}
		})
	}
}

func TestScheduledVerificationRestartAndRestore(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour, VerifyInterval: 24 * time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	raw := nativeIngestFixture(t, r, media, 3)
	for range 3 {
		catMust(t, runIngestBoundary(ctx, r, raw, nil))
	}
	rows, e := verificationRows(ctx, r.catalogue, "", "")
	catMust(t, e)
	if len(rows) != 3 {
		t.Fatal(rows)
	}
	v, e := loadVerificationTarget(ctx, r.catalogue, rows[0].podcast, rows[0].episode)
	catMust(t, e)
	count := func(r *archiveRoots) int {
		var n int
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE checked_at IS NOT NULL`).Scan(&n)
		}))
		return n
	}
	state := func(r *archiveRoots) (int64, string) {
		var ts sql.NullInt64
		var cursor string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT verification_started,verification_cursor FROM archive`).Scan(&ts, &cursor)
		}))
		return ts.Int64, cursor
	}
	now := time.Now().UTC().Truncate(time.Second)
	neverYield := func() bool { return false }
	catMust(t, scheduledVerification(ctx, r, 0, now, v.size, neverYield))
	if count(r) != 0 {
		t.Fatal("off verified")
	}
	catMust(t, scheduledVerification(ctx, r, 24*time.Hour, now, v.size, func() bool { return true }))
	if ts, cursor := state(r); ts != 0 || cursor != "" {
		t.Fatal("yield changed schedule")
	}
	catMust(t, scheduledVerification(ctx, r, 24*time.Hour, now, v.size, neverYield))
	if count(r) != 1 {
		t.Fatal("cap failed")
	}
	if ts, cursor := state(r); ts != now.UnixMilli() || cursor != rows[0].episode {
		t.Fatal("cursor not recorded")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catMust(t, scheduledVerification(ctx, r, 24*time.Hour, now.Add(time.Hour), v.size, neverYield))
	if count(r) != 1 {
		t.Fatal("restart reset schedule")
	}
	catMust(t, scheduledVerification(ctx, r, 24*time.Hour, now.Add(24*time.Hour), v.size, neverYield))
	if count(r) != 2 {
		t.Fatal("cursor did not progress")
	}
	started, cursor := state(r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		if ts, c := state(rest); ts != started || c != cursor || count(rest) != 2 {
			t.Fatal("lost verification state on restore")
		}
		catMust(t, rest.Close())
	}
}

func TestVerificationManagementAndStatus(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	p := "/podcasts/" + publicID(testPodcastID)
	check := func(want string) {
		s, e := summarizeCatalogue(ctx, r.catalogue, testPodcastID, true)
		catMust(t, e)
		if s.integrity.Owned != 1 || s.integrity.Eligible != 1 || s.rows[0].State != want {
			t.Fatalf("wrong state: %+v %+v", s.integrity, s.rows)
		}
		if s.integrity.Verified+s.integrity.Unchecked+s.integrity.Stale+s.integrity.Pending+s.integrity.Missing+s.integrity.Damaged+s.integrity.Unreadable+s.integrity.Ambiguous+s.integrity.Held+s.integrity.Skipped != 1 {
			t.Fatal("nonexclusive buckets")
		}
	}
	check("Unchecked")
	if w := request(h, protectedRequest("GET", p+"/verify", nil)); w.Code != 405 {
		t.Fatal(w.Code)
	}
	if w := request(h, postRequest(p+"/verify", testSession{session.cookie, "wrong"}, nil)); w.Code != 403 {
		t.Fatal(w.Code)
	}
	vals := url.Values{"episode": {testEpisodeID}}
	if w := request(h, postRequest(p+"/verify", session, vals)); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if w := request(h, postRequest(p+"/verify", session, vals)); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if len(app.scheduler.queue) != 1 {
		t.Fatal("not coalesced")
	}
	job, ok := app.scheduler.pop()
	if !ok {
		t.Fatal("no job")
	}
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(job.id) != "verified" {
		t.Fatal("job failed")
	}
	check("Verified")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET checked_at=1577836800000`)
		return e
	}))
	check("Stale")
	catMust(t, os.Remove(filepath.Join(media, "Example", testFinalName)))
	_, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, testEpisodeID, maxEpisodeBytes)
	catMust(t, e)
	check("Missing")
	if w := request(h, postRequest(p+"/verify", session, nil)); w.Code != 202 {
		t.Fatal(w.Code)
	}
	job, ok = app.scheduler.pop()
	if !ok {
		t.Fatal("no archive verification job")
	}
	app.scheduler.runJob(job)
	if w := request(h, protectedRequest("GET", "/jobs/"+job.id, nil)); w.Code != 200 || !strings.Contains(w.Body.String(), "degraded; coverage: complete; audio checked: 1") || !strings.Contains(w.Body.String(), "audio missing: 1") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(h, protectedRequest("GET", "/", nil)); w.Code != 200 || !strings.Contains(w.Body.String(), "Degraded") || !strings.Contains(w.Body.String(), "Missing") {
		t.Fatalf("card %d %s", w.Code, w.Body.String())
	}
	catMust(t, os.WriteFile(filepath.Join(media, "Example", testFinalName), data, 0640))
	ids, e := app.scheduler.enqueue([]schedulerJob{{kind: "verify", slug: testPodcastID, episode: testEpisodeID}})
	catMust(t, e)
	if !app.scheduler.cancelVerify(ids[0]) || app.scheduler.jobStatus(ids[0]) != "cancelled" {
		t.Fatal("queue cancellation")
	}
	check("Missing")
	ids, e = app.scheduler.enqueue([]schedulerJob{{kind: "verify", slug: testPodcastID, episode: testEpisodeID}})
	catMust(t, e)
	job, ok = app.scheduler.pop()
	if !ok || !app.scheduler.cancelVerify(ids[0]) {
		t.Fatal("running cancellation")
	}
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(job.id) != "cancelled" {
		t.Fatal("running job not cancelled")
	}
	check("Missing")
}

// A completed examination and a successful integrity result are distinct.
// Exercise actual stored objects across the row budget, then a second pass.
// A refused or cancelled observation must never report status complete.
func TestArchiveVerificationCoverageAndOutcomes(t *testing.T) {
	ctx := context.Background()
	r, media := rssScaleArchive(t, 35, 1)
	c := r.catalogue
	folder := filepath.Join(media, "Example")
	name := func(i int) string { return filepath.Join(folder, fmt.Sprintf("synthetic-%d.mp3", i)) }
	original, e := os.ReadFile(name(1))
	catMust(t, e)
	catMust(t, os.Remove(name(1)))
	damaged := bytes.Clone(original)
	damaged[0] ^= 1
	catMust(t, os.WriteFile(name(2), damaged, 0640))
	catMust(t, os.Link(name(3), name(3)+".alias"))
	// Verify the permission-denied path on the ordinary non-root test runner.
	// UID 0 can read mode-000 files, so do not claim that observation there.
	unreadable := 0
	if os.Geteuid() != 0 {
		catMust(t, os.Chmod(name(4), 0))
		t.Cleanup(func() { _ = os.Chmod(name(4), 0640) })
		unreadable = 1
	} else {
		t.Log("permission-denied file control requires non-root execution")
	}
	baseline := catalogueDigest(original)
	check := func(observed int) {
		t.Helper()
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			var n, changed int
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE checked_at IS NOT NULL`).Scan(&n); e != nil {
				return e
			}
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE final_sha256<>? OR raw_sha256<>?`, baseline, baseline).Scan(&changed); e != nil {
				return e
			}
			if n != observed || changed != 0 {
				t.Fatal("incorrect verification coverage or changed baseline", n, changed)
			}
			return nil
		}))
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	report, e := verifyPodcast(cancelled, r, testPodcastID, "")
	if !errors.Is(e, context.Canceled) || report.Status != "cancelled" || report.Coverage != "cancelled" || report.Observed != 0 || report.CompanionsObserved != 0 {
		t.Fatalf("cancelled report: %+v %v", report, e)
	}
	check(0)
	// A failed request before a single observation is not a complete pass.
	report, e = verifyPodcast(ctx, r, testPodcastID, "invalid-id")
	if e == nil || report.Status != "incomplete" || report.Coverage != "incomplete" {
		t.Fatalf("refused report: %+v %v", report, e)
	}
	check(0)
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.Status != "partial" || report.Coverage != "partial" || report.Observed+report.CompanionsObserved != maxVerificationRows {
		t.Fatalf("bounded report: %+v", report)
	}
	check(report.Observed)
	// Oldest-first continuation reaches every previously unchecked object.
	report, e = verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.Status != "partial" || report.Coverage != "partial" || report.Observed+report.CompanionsObserved != maxVerificationRows {
		t.Fatalf("second bounded report: %+v", report)
	}
	check(35)
	// Episode-level reports agree with the durable observations, including
	// the associated retained transcript. No successful check replaces bytes.
	for i, want := range []string{"missing", "mismatch", "ambiguous", "verified", "verified"} {
		if i == 3 && unreadable != 0 {
			want = "unreadable"
		}
		report, e := verifyPodcast(ctx, r, testPodcastID, fmt.Sprintf("%032x", i+1))
		catMust(t, e)
		if report.Status != want || report.Coverage != "complete" || report.AudioOutcomes[want] != 1 || report.CompanionOutcomes["verified"] != 1 {
			t.Fatalf("episode %d: %+v", i+1, report)
		}
	}
	repairAbsent(t, name(1))
	repairBytes(t, name(2), damaged)
	repairBytes(t, name(3), original)
	repairBytes(t, name(3)+".alias", original)
	check(35)
}
