package podcairn

import (
	"context"
	"database/sql"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func managementHidden(t *testing.T, body, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`).FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("missing management form field %s", name)
	}
	return m[1]
}

func TestRSSManagementConfirmationScope(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	other, e := createCatalogueSubscription(ctx, r, nativeTestClient(t, ctx, &count, &reject), "https://media.invalid/feed")
	catMust(t, e)
	otherPath := "/podcasts/" + publicID(other) + "/distribution"
	title := strings.Repeat("Archive & <Example> ", 20)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET title=? WHERE podcast_id IN (?,?)`, title, testPodcastID, other)
		return e
	}))
	app := &App{Roots: r, DataDir: media, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	g := testGate(t, app)
	app.rss = newRSSDelivery(ctx, r, g.origin)
	g.rss = app.rss
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	get := func(path string) string {
		time.Sleep(140 * time.Millisecond) // Exercise normal paced management requests.
		q := protectedRequest("GET", path, nil)
		q.AddCookie(s.cookie)
		w := request(h, q)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	post := func(path string, form url.Values, status int) string {
		time.Sleep(140 * time.Millisecond)
		w := request(h, postRequest(path, s, form))
		if w.Code != status {
			t.Fatalf("%s: %d want %d", form.Get("action"), w.Code, status)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cache policy")
		}
		return w.Body.String()
	}
	action := func(path, action string, status int) string {
		return post(path, url.Values{"action": {action}}, status)
	}
	prepare := func(path, action, grant string) url.Values {
		b := post(path, url.Values{"action": {"prepare-" + action}, "grant": {grant}}, 200)
		if !strings.Contains(b, map[string]string{"rotate": "Replace login?", "revoke": "Revoke login?", "reactivate": "Approve restored login?", "disable": "Turn off "}[action]) || !strings.Contains(b, "Cancel") || grant != "" && !strings.Contains(b, grant) {
			t.Fatal("incomplete confirmation page")
		}
		return url.Values{"action": {action}, "grant": {grant}, "confirmation": {managementHidden(t, b, "confirmation")}, "activation": {managementHidden(t, b, "activation")}}
	}
	if !strings.Contains(get("/settings/distribution"), "Private RSS settings") || !strings.Contains(get(path), publicID(testPodcastID)) {
		t.Fatal("scope missing")
	}
	action("/settings/distribution", "enable", 303)
	action(path, "enable", 303)
	for _, p := range []string{path, otherPath} {
		if !strings.Contains(get(p), html.EscapeString(strings.TrimSpace(title))) {
			t.Fatal("long safe title missing or not escaped")
		}
	}
	cred := func(label string) (string, string) {
		b := post(path, url.Values{"action": {"create"}, "label": {label}}, 200)
		m := regexp.MustCompile(`Username: <code>([A-Za-z0-9._-]{1,32})</code>.*Password: <code>([A-Za-z0-9_-]{43})</code>`).FindStringSubmatch(b)
		if len(m) != 3 {
			t.Fatal("one-time credentials missing")
		}
		var id string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT grant_id FROM rss_grants WHERE podcast_id=? AND login_name=?`, testPodcastID, m[1]).Scan(&id)
		}))
		return id, m[2]
	}
	a, secret := cred("Phone")
	b, _ := cred("Phone")
	if a == b {
		t.Fatal("duplicate credential identity")
	}
	page := get(path)
	if strings.Contains(page, secret) || !strings.Contains(page, a) || !strings.Contains(page, b) || strings.Count(page, "<h3>Phone</h3>") != 2 {
		t.Fatal("incorrect scoped credential list")
	}
	for _, label := range []string{strings.Repeat("a", 41), "https://example.invalid", a, "control\nvalue"} {
		post(path, url.Values{"action": {"create"}, "label": {label}}, 400)
	}
	catalogueCount(t, r.catalogue, "rss_grants", 2)
	post(path, url.Values{"action": {"rotate"}, "grant": {a}}, 409)
	confirm := prepare(path, "rotate", a)
	// The first step and a normal GET (Cancel) have no write effect.
	get(path)
	catalogueCount(t, r.catalogue, "rss_grants", 2)
	tampered := url.Values{"action": {"revoke"}, "grant": {a}, "confirmation": {confirm.Get("confirmation")}, "activation": {""}}
	post(path, tampered, 409)
	tampered.Set("action", "rotate")
	tampered.Set("grant", b)
	post(path, tampered, 409)
	post("/settings/distribution", confirm, 409)
	post(otherPath, confirm, 409)
	if strings.Contains(get(otherPath), a) || strings.Contains(get(otherPath), b) {
		t.Fatal("grant leaked across archives")
	}
	secondSession := sessionFor(t, g)
	if w := request(h, postRequest(path, secondSession, confirm)); w.Code != 409 {
		t.Fatal("different session accepted", w.Code)
	}
	wrong := postRequest(path, testSession{s.cookie, "wrong"}, confirm)
	if w := request(h, wrong); w.Code != 403 {
		t.Fatal("CSRF accepted")
	}
	result := post(path, confirm, 200)
	if !strings.Contains(result, "New login — Phone") || strings.Contains(result, secret) {
		t.Fatal("rotation result")
	}
	catalogueCount(t, r.catalogue, "rss_grants", 2)
	post(path, confirm, 409)
	if strings.Contains(get(path), a) {
		t.Fatal("old grant retained")
	}
	rev := prepare(path, "revoke", b)
	post(path, rev, 303)
	post(path, rev, 409)
	catalogueCount(t, r.catalogue, "rss_grants", 1)
	dis := prepare(path, "disable", "")
	post(path, dis, 303)
	action(path, "enable", 303)
	post(path, dis, 409)
	global := prepare("/settings/distribution", "disable", "")
	post("/settings/distribution", global, 303)
	action("/settings/distribution", "enable", 303)
	post("/settings/distribution", global, 409)
	// Restricted archive retains revoke authority and generic safe identity.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET metadata_history_unknown=1 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	if !strings.Contains(get(path), "<h1>Podcast</h1>") {
		t.Fatal("unsafe generic title")
	}
	catalogueCount(t, r.catalogue, "rss_grants", 1)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET held_reason='folder-unavailable' WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	if !strings.Contains(get(path), ">Not right now</span>") {
		t.Fatal("restricted state missing")
	}
	var last string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT grant_id FROM rss_grants WHERE podcast_id=?`, testPodcastID).Scan(&last)
	}))
	post(path, prepare(path, "revoke", last), 303)
	catalogueCount(t, r.catalogue, "rss_grants", 0)
}

func TestRequalificationManagementSelection(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 2)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	// Actual same-title held entries; ordinal and ID remain distinct.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unsupported-content-type',title='Same title' WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	var ids []string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY ordinal`, testPodcastID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}))
	if len(ids) != 2 {
		t.Fatal("fixture")
	}
	app := &App{Roots: r, DataDir: media, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	base := "/podcasts/" + publicID(testPodcastID)
	path := base + "/requalify/" + ids[0]
	q := protectedRequest("GET", path, nil)
	q.AddCookie(s.cookie)
	w := request(h, q)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, base+"#episodes") || !strings.Contains(body, "Episode #2") || !strings.Contains(body, ids[0]) || strings.Contains(body, ids[1]) {
		t.Fatal("incorrect selection view")
	}
	form := url.Values{"confirm": {"requalify"}, "generation": {managementHidden(t, body, "generation")}, "source": {managementHidden(t, body, "source")}, "confirmation": {managementHidden(t, body, "confirmation")}}
	if w = request(h, postRequest(base+"/requalify/"+ids[1], s, form)); w.Code != 409 {
		t.Fatal("wrong episode accepted", w.Code)
	}
	if len(app.scheduler.queue) != 0 {
		t.Fatal("wrong episode queued")
	}
	if w = request(h, postRequest(path, s, form)); w.Code != http.StatusAccepted {
		t.Fatal("correct selection refused", w.Code)
	}
	if len(app.scheduler.queue) != 1 || app.scheduler.queue[0].episode != ids[0] {
		t.Fatal("wrong queued target")
	}
	// Changing archive generation invalidates a previously rendered confirmation.
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	if w = request(h, postRequest(path, s, form)); w.Code != 409 {
		t.Fatal("stale selection accepted", w.Code)
	}
}

func TestManagementConfirmationExpiry(t *testing.T) {
	r, _ := http.NewRequest("POST", "https://example.invalid", nil)
	r = r.WithContext(context.WithValue(r.Context(), confirmationKey{}, "synthetic-session"))
	fields := []string{"rss", "archive", "revoke", "grant", ""}
	for _, delta := range []time.Duration{-time.Second, confirmationTTL + time.Minute} {
		deadline := strconv.FormatInt(time.Now().Add(delta).Unix(), 10)
		if validConfirmation(r, deadline+"."+confirmationMAC(r, deadline, fields...), fields...) {
			t.Fatal("out-of-window confirmation accepted")
		}
	}
	token := issueConfirmation(r, fields...)
	if !validConfirmation(r, token, fields...) || validConfirmation(r, token+"a", fields...) {
		t.Fatal("confirmation integrity")
	}
}
