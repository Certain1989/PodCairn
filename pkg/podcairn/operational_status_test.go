package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMinimalOperationalProbes(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	probe := func(method, path string) *http.Request {
		t.Helper()
		r := protectedRequest(method, path, nil)
		r.Header.Del("Authorization")
		return r
	}
	for _, tc := range []struct{ path, body string }{{"/livez", `{"status":"live"}`}, {"/readyz", `{"status":"ready"}`}} {
		for _, method := range []string{"GET", "HEAD"} {
			w := request(h, probe(method, tc.path))
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Content-Type") != "application/json" {
				t.Fatal(tc.path, method, w.Code, w.Header())
			}
			want := tc.body + "\n"
			if method == "HEAD" {
				want = ""
			}
			if w.Body.String() != want {
				t.Fatal("unexpected probe body")
			}
		}
	}
	for _, tc := range []struct{ method, path string }{{"POST", "/livez"}, {"GET", "/livez?synthetic-secret"}, {"GET", "/readyz?"}, {"GET", "/%6civez"}, {"GET", "/livez/"}, {"GET", "/healthz"}, {"GET", "/status.json"}, {"GET", "/"}} {
		if w := request(h, probe(tc.method, tc.path)); w.Code != 401 {
			t.Fatal("unexpected anonymous access", tc.method, tc.path, w.Code)
		}
	}
	for _, mutate := range []func(*http.Request){func(r *http.Request) { r.Host = "other.invalid" }, func(r *http.Request) { r.RemoteAddr = "192.0.2.1:1234" }, func(r *http.Request) { r.Header.Del("X-Forwarded-Proto") }} {
		r := probe("GET", "/livez")
		mutate(r)
		if w := request(h, r); w.Code != 403 {
			t.Fatal("probe bypassed transport trust", w.Code)
		}
	}
}

func TestReadinessBindingFaults(t *testing.T) {
	r, _, media := syntheticArchive(t)
	app := &App{Roots: r}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	check := func(want int) {
		t.Helper()
		req := protectedRequest("GET", "/readyz", nil)
		req.Header.Del("Authorization")
		w := request(h, req)
		if w.Code != want || strings.Contains(w.Body.String(), r.id) || strings.Contains(w.Body.String(), media) {
			t.Fatal("readiness status", w.Code, w.Body.String())
		}
	}
	check(200)
	// Contention is unavailability, not process death or recovery poisoning.
	r.catalogue.mu.Lock()
	check(503)
	r.catalogue.mu.Unlock()
	check(200)
	marker := filepath.Join(media, archivePrivate, archiveSentinel)
	catMust(t, os.Rename(marker, marker+".synthetic"))
	check(503)
	catMust(t, os.Rename(marker+".synthetic", marker))
	check(200)
	catMust(t, os.Chmod(media, 0700))
	check(503)
	catMust(t, os.Chmod(media, 0750))
	check(200)
	r.catalogue.requireRecovery()
	check(503)
	req := protectedRequest("GET", "/livez", nil)
	req.Header.Del("Authorization")
	if w := request(h, req); w.Code != 200 || w.Body.String() != "{\"status\":\"live\"}\n" {
		t.Fatal("recovery required is not liveness", w.Code)
	}
}

func TestOperationalStatusRecordedAndDevices(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	r := app.Roots
	now := time.Now()
	g := testGate(t, app)
	h := g.middleware(app.routes())
	w := request(h, protectedRequest("GET", "/status.json", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-secret") || strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), r.id) {
		t.Fatal("unsafe or unavailable status", w.Code)
	}
	var v operationalStatus
	catMust(t, json.Unmarshal(w.Body.Bytes(), &v))
	if v.Readiness != "ready" || v.Recorded == nil || !v.Recorded.ActiveSubscriptions || !v.Recorded.PendingAudio || v.Recorded.EpisodeFaults || v.Scheduler.State != "unknown" || v.Backup != "not-configured" {
		t.Fatal("initial observations incorrect", v)
	}
	// The underlying device is the same even though the archive roots are
	// distinct. The status must expose a single reservation, not two copies.
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(r.media.Fd()), &st))
	release, e := sharedDisk.reserveDevice(uint64(st.Dev), func() (int64, int64, error) { return 64 << 30, 128 << 30, nil }, 12345)
	catMust(t, e)
	defer release()
	devices := operationalStorage(r)
	if len(devices) != 1 || len(devices[0].Roots) != 2 || devices[0].ReservedBytes == nil || *devices[0].ReservedBytes != 12345 || devices[0].CapacityBytes == nil {
		t.Fatal("device accounting", devices)
	}
	release()
	sharedDisk.Lock()
	devices = operationalStorage(r)
	sharedDisk.Unlock()
	if len(devices) != 1 || devices[0].State != "unknown" || devices[0].ReservedBytes != nil {
		t.Fatal("busy reservation ledger misreported", devices)
	}
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET error_code='synthetic-fault' WHERE podcast_id=?`, id)
		return e
	}))
	r.stagingInventoryIncomplete.Store(true)
	app.activity.markCoordinator("idle", now, time.Minute, false)
	v = app.operationalStatus(ctx, now)
	if v.Recorded == nil || v.Recorded.ActiveSubscriptions || !v.Recorded.PausedSubscriptions || !v.Recorded.EpisodeFaults || !v.Recorded.StageInventoryPartial || v.Scheduler.State != "paused" || v.Scheduler.Verification != "disabled" {
		t.Fatal("recorded problem or paused state missing", v)
	}
	if v = app.operationalStatus(ctx, now.Add(2*time.Minute)); v.Scheduler.State != "stalled" || v.Readiness != "ready" {
		t.Fatal("stalled scheduler confused with readiness", v)
	}
	app.activity.markCoordinator("busy", now.Add(-schedulerBusyWindow), schedulerBusyWindow, true)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_bytes=50,verification_objects=2,verification_class=1,verification_wrapped=3,verification_pass_complete=0 WHERE singleton=1`, now.UnixMilli())
		return e
	}))
	_, op := app.activity.begin(ctx, "Synthetic", "", "")
	op.update(func(v *acquisitionObservation) { v.Bytes++ })
	v = app.operationalStatus(ctx, time.Now())
	if v.Scheduler.State != "busy" || v.Scheduler.Verification != "configured" || v.Scheduler.LastProgress == nil || v.Scheduler.LastProgress.Before(now) || v.Scheduler.PassStarted == nil || v.Scheduler.PassBytes != 50 || v.Scheduler.PassObjects != 2 || v.Scheduler.PassClass != "cover" || v.Scheduler.PassWrapped != 3 || v.Scheduler.PassComplete == nil || *v.Scheduler.PassComplete {
		t.Fatal("actual progress not observed", v.Scheduler)
	}
	op.finish("Synthetic complete")
	// Restart creates an unknown process-local scheduler observation. The
	// catalogue fault evidence remains authoritative across processes.
	fresh := &App{Roots: r}
	v = fresh.operationalStatus(ctx, time.Now())
	if v.Scheduler.State != "unknown" || v.Recorded == nil || !v.Recorded.EpisodeFaults {
		t.Fatal("restart invented progress or lost recorded fault", v)
	}
}

func TestOperationalStatusQueryPlan(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+operationalRecordedSQL, 1, 2)
		if e != nil {
			return e
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var a, b, c int
			var line string
			if e = rows.Scan(&a, &b, &c, &line); e != nil {
				return e
			}
			plan.WriteString(line + "\n")
		}
		for _, index := range []string{"podcast_operational_active", "podcast_operational_paused", "podcast_operational_restricted", "episode_operational_pending", "episode_operational_fault", "episode_operational_unchecked", "episode_operational_checked", "companion_operational_unretained", "companion_operational_fault", "companion_file_operational_fault", "episode_observation_age", "artwork_observation_age", "companion_verification_age", "companion_file_observation_age"} {
			if !strings.Contains(plan.String(), index) {
				t.Errorf("missing bounded existence index %s:\n%s", index, plan.String())
			}
		}
		if strings.Contains(plan.String(), "USE TEMP B-TREE") {
			t.Fatalf("unbounded sort in status plan: %s", plan.String())
		}
		t.Log(plan.String())
		return rows.Err()
	}))
}

func TestOperationalSchedulerIdleAndStop(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	app := &App{Roots: r, Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	app.scheduler = s
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.runNative(time.Minute, time.Minute) }()
	defer func() {
		cancel()
		select {
		case <-stopped:
			if app.activity.schedulerStatus(time.Now(), nil).State != "stopped" {
				t.Error("idle coordinator did not report shutdown")
			}
		case <-time.After(10 * time.Second):
			t.Error("idle coordinator did not stop")
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if app.activity.schedulerStatus(time.Now(), nil).State == "idle" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("empty archive coordinator did not become idle")
}

func TestOperationalFileCompanionObservation(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	original := []byte("Synthetic transcript. Only ordinary public words.\n")
	app := &App{Roots: r}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	observation := func() *operationalRecorded {
		t.Helper()
		w := request(h, protectedRequest("GET", "/status.json", nil))
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		var v operationalStatus
		catMust(t, json.Unmarshal(w.Body.Bytes(), &v))
		if v.Recorded == nil {
			t.Fatal("recorded evidence unavailable")
		}
		return v.Recorded
	}
	if v := observation(); !v.UnretainedCompanions || v.CompanionMismatch {
		t.Fatal("pending companion not distinguished from recorded fault", v)
	}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, original, "text/plain"), nil
	})
	_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&id)
	}))
	check := func(expected string, fault bool) {
		t.Helper()
		s, _, e := verifyCompanion(ctx, r, testPodcastID, id, 1<<20)
		catMust(t, e)
		if s != expected {
			t.Fatalf("verification=%s want %s", s, expected)
		}
		v := observation()
		if v.CompanionMismatch != fault || v.UnretainedCompanions {
			t.Fatalf("recorded status=%+v want fault=%t", v, fault)
		}
	}
	check("verified", false)
	name := testCompanionPath(t, r, id)
	catMust(t, os.Remove(name))
	check("missing", true)
	catMust(t, os.WriteFile(name, []byte("damaged transcript"), 0600))
	check("mismatch", true)
	catMust(t, os.WriteFile(name, original, 0600))
	check("verified", false)
}

// Exercise actual indexed seeks on a large catalogue, separately from media IO.
func TestOperationalOldestObservationScale(t *testing.T) {
	r, _ := rssScaleArchive(t, 10000, 0)
	ctx := t.Context()
	now := time.Now().UTC()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET checked_at=?+ordinal`, now.UnixMilli()-20000)
		return e
	}))
	start := time.Now()
	first := readOperationalRecorded(ctx, r, now)
	if first == nil || first.OldestKnownObservation == nil || first.OldestKnownObservation.UnixMilli() != now.UnixMilli()-19999 {
		t.Fatalf("oldest: %+v", first)
	}
	t.Logf("first projection: %s", time.Since(start))
	start = time.Now()
	for i := 0; i < 1000; i++ {
		v := readOperationalRecorded(ctx, r, now)
		if v == nil || v.OldestKnownObservation == nil || !v.OldestKnownObservation.Equal(*first.OldestKnownObservation) {
			t.Fatal("projection changed")
		}
	}
	t.Logf("1000 warm projections over 10000 audio rows: %s", time.Since(start))
}
