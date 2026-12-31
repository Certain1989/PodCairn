package podcairn

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSnapshotCivilSchedule(t *testing.T) {
	p := snapshotPolicy{true, 127, 150, 7, "Europe/Berlin"}
	for _, tc := range []struct{ after, want string }{
		{"2026-03-28T02:00:00Z", "2026-03-30T00:30:00Z"}, // skip nonexistent 02:30
		{"2026-10-24T05:00:00Z", "2026-10-25T00:30:00Z"}, // first fold
		{"2026-10-25T00:30:00Z", "2026-10-26T01:30:00Z"}, // no repeat at second fold
		{"2026-10-25T01:00:00Z", "2026-10-26T01:30:00Z"},
	} {
		t.Run(tc.after, func(t *testing.T) {
			after, e := time.Parse(time.RFC3339, tc.after)
			catMust(t, e)
			want, e := time.Parse(time.RFC3339, tc.want)
			catMust(t, e)
			got, e := p.next(after)
			catMust(t, e)
			if !got.Equal(want) {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
	// Each independently invalid policy field must be rejected; disabled
	// scheduling permits zero retention but enabled scheduling does not.
	for _, tc := range []struct {
		name   string
		policy snapshotPolicy
	}{
		{"weekday-zero", snapshotPolicy{Enabled: true, Minute: 150, Keep: 7, Zone: "UTC"}},
		{"weekday-outside-mask", snapshotPolicy{Enabled: true, Weekdays: 128, Minute: 150, Keep: 7, Zone: "UTC"}},
		{"minute-negative", snapshotPolicy{Enabled: true, Weekdays: 127, Minute: -1, Keep: 7, Zone: "UTC"}},
		{"minute-next-day", snapshotPolicy{Enabled: true, Weekdays: 127, Minute: 1440, Keep: 7, Zone: "UTC"}},
		{"retention-negative", snapshotPolicy{Weekdays: 127, Minute: 150, Keep: -1, Zone: "UTC"}},
		{"retention-too-large", snapshotPolicy{Weekdays: 127, Minute: 150, Keep: maxSnapshotRetention + 1, Zone: "UTC"}},
		{"enabled-zero-retention", snapshotPolicy{Enabled: true, Weekdays: 127, Minute: 150, Zone: "UTC"}},
		{"empty-zone", snapshotPolicy{Weekdays: 127, Minute: 150, Keep: 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, e := tc.policy.location(); !errors.Is(e, errSnapshotPolicy) {
				t.Fatal("invalid snapshot policy admitted", e)
			}
		})
	}
	for _, valid := range []snapshotPolicy{
		{Weekdays: 1, Minute: 0, Keep: 0, Zone: "UTC"},
		{Enabled: true, Weekdays: 127, Minute: 1439, Keep: maxSnapshotRetention, Zone: "UTC"},
	} {
		_, e := valid.location()
		catMust(t, e)
	}

	p.Weekdays = 1 << uint(time.Sunday)
	after := time.Date(2026, 3, 28, 2, 0, 0, 0, time.UTC)
	got, e := p.next(after)
	catMust(t, e)
	if got != time.Date(2026, 4, 5, 0, 30, 0, 0, time.UTC) {
		t.Fatal(got)
	}
	for _, zone := range []string{"Local", "/etc/localtime", "../UTC", "invalid/timezone"} {
		p.Zone = zone
		if _, e := p.next(after); !errors.Is(e, errSnapshotPolicy) {
			t.Fatal("bad timezone admitted", zone, e)
		}
	}
}

func TestSnapshotSchedulePersistence(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s := newSnapshotScheduler(ctx, r, filepath.Join(t.TempDir(), "absent"), false)
	now := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	v, e := loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Configured || v.Enabled || v.Keep != 7 {
		t.Fatal(v)
	}
	if _, started, e := s.claim(ctx, now, false); e != nil || started {
		t.Fatal("default attempted backup", e)
	}
	p := defaultSnapshotPolicy()
	p.Enabled = true
	catMust(t, s.configure(ctx, p, now, currentSnapshotPolicyToken(t, r.catalogue)))
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if !v.Enabled || catalogueTime(v.Next) != time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC) {
		t.Fatal(v)
	}
	// A stale duplicate save with an already-current desired policy cannot
	// postpone the durable scheduled occurrence.
	firstDue := v.Next
	catMust(t, s.configure(ctx, p, now.Add(24*time.Hour), defaultSnapshotPolicy().token()))
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Next != firstDue {
		t.Fatal("duplicate save moved deadline", v.Next, firstDue)
	}
	missed := now.Add(4 * 24 * time.Hour)
	_, started, e := s.claim(ctx, missed, false)
	catMust(t, e)
	if !started {
		t.Fatal("missed occurrence not coalesced")
	}
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Result != "running" || catalogueTime(v.Next) != time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC) {
		t.Fatal(v)
	}
	// A process restart leaves the consumed deadline advanced, not a false success.
	restart := newSnapshotScheduler(ctx, r, s.path, false)
	catMust(t, restart.recover(ctx))
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Result != "interrupted" || v.Success.Valid {
		t.Fatal(v)
	}
	if _, started, e = restart.claim(ctx, missed, false); e != nil || started {
		t.Fatal("replayed missed occurrences", e)
	}
	p.Keep = 0
	catMust(t, restart.configure(ctx, p, missed, currentSnapshotPolicyToken(t, r.catalogue)))
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Enabled || v.Next.Valid || v.Keep != 0 {
		t.Fatal(v)
	}
	if _, started, e = restart.claim(ctx, missed, true); e != nil || !started {
		t.Fatal("explicit disabled manual attempt refused", e)
	}
	catMust(t, restart.finish("snapshot-unverified", false, missed))
	v, e = loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Result != "snapshot-unverified" || v.Success.Valid {
		t.Fatal(v)
	}
}

func TestSnapshotSchedulerManualAndDisabledRetention(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s := newSnapshotScheduler(ctx, r, root, false)
	defer func() { cancel(); s.wg.Wait() }()
	now := time.Now()
	p := defaultSnapshotPolicy()
	p.Keep = 1
	catMust(t, s.configure(ctx, p, now, currentSnapshotPolicyToken(t, r.catalogue)))
	for i := 0; i < 2; i++ {
		accepted, e := s.start(ctx, now.Add(time.Duration(i)*time.Minute), true)
		catMust(t, e)
		if !accepted {
			t.Fatal("manual refused")
		}
		s.wg.Wait()
		v, e := loadSnapshotSchedule(ctx, r.catalogue)
		catMust(t, e)
		if v.Result != "success" || !v.Success.Valid {
			t.Fatal(v)
		}
	}
	entries, e := os.ReadDir(filepath.Join(root, catalogueSnapshotDir))
	catMust(t, e)
	n := 0
	for _, v := range entries {
		if snapshotCandidateName(v.Name()) {
			n++
		}
	}
	if n != 2 {
		t.Fatal("disabled policy pruned", n)
	}
	p.Enabled = true
	catMust(t, s.configure(ctx, p, now, currentSnapshotPolicyToken(t, r.catalogue)))
	accepted, e := s.start(ctx, now.Add(2*time.Minute), true)
	catMust(t, e)
	if !accepted {
		t.Fatal("manual refused")
	}
	s.wg.Wait()
	entries, e = os.ReadDir(filepath.Join(root, catalogueSnapshotDir))
	catMust(t, e)
	n = 0
	for _, v := range entries {
		if snapshotCandidateName(v.Name()) {
			n++
		}
	}
	if n != 1 {
		t.Fatal("positive policy failed to rotate", n)
	}
	// The optional worker does not create its missing destination and does not
	// poison the catalogue on a failed manual attempt.
	s.path = filepath.Join(root, "missing")
	accepted, e = s.start(ctx, now.Add(3*time.Minute), true)
	catMust(t, e)
	if !accepted {
		t.Fatal("manual refused")
	}
	s.wg.Wait()
	v, e := loadSnapshotSchedule(ctx, r.catalogue)
	catMust(t, e)
	if v.Result == "success" || !v.Success.Valid || r.catalogue.recoveryRequired() {
		t.Fatal(v)
	}
}

func TestSnapshotManagementForms(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := browserDocumentApp(t)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	app.backup = newSnapshotScheduler(ctx, app.Roots, root, false)
	defer func() { cancel(); app.backup.wg.Wait() }()
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	r := protectedRequest("GET", "/backup", nil)
	r.Header.Del("Authorization")
	if w := request(h, r); w.Code != 401 {
		t.Fatal("anonymous management admitted", w.Code)
	}
	w := request(h, protectedRequest("GET", "/backup", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<h1>Backups</h1>") || !strings.Contains(w.Body.String(), "Backup now") || len(w.Result().Cookies()) != 1 {
		t.Fatal("backup document unavailable", w.Code)
	}
	settings := url.Values{"action": {"settings"}, "enabled": {"yes"}, "day": {"1", "4"}, "clock": {"03:30"}, "zone": {"Europe/Berlin"}, "keep": {"4"}, "policy-token": {defaultSnapshotPolicy().token()}}
	if w = request(h, postRequest("/settings/backups", testSession{s.cookie, "wrong"}, settings)); w.Code != 403 {
		t.Fatal("CSRF accepted", w.Code)
	}
	if w = request(h, postRequest("/settings/backups", s, settings)); w.Code != 303 || w.Header().Get("Location") != "/settings/backups" {
		t.Fatal("policy not saved", w.Code, w.Body.String())
	}
	v, e := loadSnapshotSchedule(ctx, app.Roots.catalogue)
	catMust(t, e)
	if !v.Enabled || v.Weekdays != 18 || v.Minute != 210 || v.Keep != 4 {
		t.Fatal(v)
	}
	if w = request(h, postRequest("/backup", s, url.Values{"action": {"now"}})); w.Code != 400 {
		t.Fatal("unconfirmed backup admitted", w.Code)
	}
	settings.Set("zone", "../UTC")
	if w = request(h, postRequest("/settings/backups", s, settings)); w.Code != 400 {
		t.Fatal("unsafe timezone accepted", w.Code)
	}
	if w = request(h, postRequest("/backup", s, url.Values{"action": {"now"}, "confirm": {"yes"}, "path": {"/foreign"}})); w.Code != 400 {
		t.Fatal("foreign path accepted", w.Code)
	}
	if w = request(h, postRequest("/backup", s, url.Values{"action": {"now"}, "confirm": {"yes"}})); w.Code != 303 {
		t.Fatal("manual backup not accepted", w.Code)
	}
	app.backup.wg.Wait()
	v, e = loadSnapshotSchedule(ctx, app.Roots.catalogue)
	catMust(t, e)
	if v.Result != "success" || !v.Success.Valid {
		t.Fatal(v)
	}
	status := app.operationalStatus(ctx, time.Now())
	if status.Backup != "success" || status.Readiness != "ready" {
		t.Fatal(status)
	}
	if got := oidcDestination(&url.URL{Path: "/backup"}); got != "/backup" {
		t.Fatal("OIDC return", got)
	}
}

func currentSnapshotPolicyToken(t *testing.T, c *catalogue) string {
	t.Helper()
	state, e := loadSnapshotSchedule(t.Context(), c)
	catMust(t, e)
	return state.snapshotPolicy.token()
}

func TestSnapshotStalePolicyPreservesCopies(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := browserDocumentApp(t)
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	app.backup = newSnapshotScheduler(ctx, app.Roots, root, false)
	defer func() { cancel(); app.backup.wg.Wait() }()
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	form := func(p snapshotPolicy) url.Values {
		token := currentSnapshotPolicyToken(t, app.Roots.catalogue)
		w := request(h, protectedRequest("GET", "/settings/backups", nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `name="policy-token" value="`+token+`"`) {
			t.Fatal("expected policy missing", w.Code)
		}
		v := url.Values{"action": {"settings"}, "policy-token": {token}, "day": {"1"}, "clock": {"03:30"}, "zone": {"UTC"}, "keep": {strconv.Itoa(p.Keep)}}
		if p.Enabled {
			v.Set("enabled", "yes")
		}
		return v
	}
	post := func(v url.Values, want int) {
		t.Helper()
		path := "/backup"
		if v.Get("action") == "settings" {
			path = "/settings/backups"
		}
		w := request(h, postRequest(path, session, v))
		if w.Code != want {
			t.Fatalf("status %d want %d: %s", w.Code, want, w.Body.String())
		}
	}
	enabled := snapshotPolicy{true, 2, 210, 1, "UTC"}
	missing := form(enabled)
	missing.Del("policy-token")
	post(missing, 400)
	post(form(enabled), 303)
	stale := form(enabled)
	disabled := form(snapshotPolicy{false, 2, 210, 0, "UTC"})
	post(disabled, 303)
	// A repeated save does not invalidate the current policy or change deadlines.
	post(disabled, 303)
	post(stale, 409)
	for i := 0; i < 2; i++ {
		post(url.Values{"action": {"now"}, "confirm": {"yes"}}, 303)
		app.backup.wg.Wait()
		state, e := loadSnapshotSchedule(ctx, app.Roots.catalogue)
		catMust(t, e)
		if state.Enabled || state.Keep != 0 || state.Result != "success" {
			t.Fatal(state)
		}
	}
	entries, e := os.ReadDir(filepath.Join(root, catalogueSnapshotDir))
	catMust(t, e)
	n := 0
	for _, v := range entries {
		if snapshotCandidateName(v.Name()) {
			n++
		}
	}
	if n != 2 {
		t.Fatal("stale policy pruned copies", n)
	}
	// A stale lower retention cannot override an increased retention either.
	post(form(enabled), 303)
	lower := form(enabled)
	post(form(snapshotPolicy{true, 2, 210, 5, "UTC"}), 303)
	post(lower, 409)
}

// A backup while the clock was ahead doesn't move the next one to that date.
func TestSnapshotScheduleAfterClockWasAhead(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s := newSnapshotScheduler(ctx, r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
	p := defaultSnapshotPolicy()
	p.Enabled, p.Keep, p.Weekdays = true, 2, 127
	now := time.Now()
	catMust(t, s.configure(ctx, p, now, currentSnapshotPolicyToken(t, r.catalogue)))
	run := func(at time.Time) bool {
		t.Helper()
		started, e := s.start(ctx, at, false)
		catMust(t, e)
		s.wg.Wait()
		return started
	}
	if !run(now.AddDate(3, 0, 0)) {
		t.Fatal("no backup while the clock was ahead")
	}
	if run(now) {
		t.Fatal("backup before it was due")
	}
	for day := 1; day <= 3; day++ {
		if !run(now.AddDate(0, 0, day)) {
			t.Fatal("no backup on day", day)
		}
	}
}
