package podcairn

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBrowserRepairReplacement(t *testing.T) {
	ctx := context.Background()
	r, _, episode, path, raw, original, item := upstreamRepairFixture(t)
	changed := append([]byte(nil), raw...)
	changed[len(changed)-1] ^= 1
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: repairFixtureClient(t, item.Enclosure.URL, changed), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	gate := testGate(t, app)
	session, other := sessionFor(t, gate), sessionFor(t, gate)
	h := gate.middleware(app.routes())
	scope := "/podcasts/" + publicID(testPodcastID) + "/repair/" + episode
	get := func(p string, s testSession) *httptest.ResponseRecorder {
		req := protectedRequest("GET", p, nil)
		req.AddCookie(s.cookie)
		return request(h, req)
	}
	post := func(action string, s testSession, v url.Values) *httptest.ResponseRecorder {
		return request(h, postRequest(scope+"/"+action, s, v))
	}
	expect := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("status %d, want %d: %s", w.Code, code, w.Body.String())
		}
	}
	queued := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		expect(w, 303)
		id := strings.TrimPrefix(w.Header().Get("Location"), "/jobs/")
		if !validRootBinding(id) {
			t.Fatal("invalid job")
		}
		return id
	}
	run := func(id string) repairJobView {
		t.Helper()
		job, ok := app.scheduler.pop()
		if !ok || job.id != id {
			t.Fatal("wrong job")
		}
		app.scheduler.runJob(job)
		view, state, ok := app.scheduler.repairView(id)
		if !ok || state != "complete" {
			t.Fatalf("repair job %s state %s", job.kind, state)
		}
		return view
	}
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &before))
	// Keep the episode table independently keyboard-scrollable and settings
	// inputs labelled; rendering does not authorize any repair operation.
	detail := get("/podcasts/"+publicID(testPodcastID), session)
	expect(detail, 200)
	for _, markup := range []string{
		`class="table episode-table" role="region" aria-label="Episode list" tabindex="0"`,
		`<label for="source-url">`, `<input id="source-url"`,
		`<label for="source-mode">`, `<select id="source-mode"`,
		`aria-label="Download episodes published after"`,
		`aria-label="Skip pattern regular expression"`,
	} {
		if !strings.Contains(detail.Body.String(), markup) {
			t.Fatalf("episode view lacks accessibility markup: %s", markup)
		}
	}
	fresh := request(h, protectedRequest("GET", scope, nil))
	expect(fresh, 200)
	if len(fresh.Result().Cookies()) != 1 {
		t.Fatal("fresh repair document did not issue a session")
	}
	expect(get(scope, session), 200)
	expect(get(scope+"/plan", session), 405)
	expect(post("plan", testSession{session.cookie, "invalid"}, url.Values{"source": {"upstream"}, "mode": {"missing-exact"}}), 403)
	expect(post("plan", session, url.Values{"source": {"upstream"}, "mode": {"missing-exact"}, "url": {"https://example.invalid/arbitrary"}}), 400)
	plan := queued(post("plan", session, url.Values{"source": {"upstream"}, "mode": {"missing-exact"}}))
	if again := queued(post("plan", session, url.Values{"source": {"upstream"}, "mode": {"missing-exact"}})); again != plan {
		t.Fatal("plan not coalesced")
	}
	run(plan)
	expect(get("/jobs/"+plan, other), 404)
	denied := request(h, protectedRequest("GET", "/jobs/"+plan, nil))
	expect(denied, 404)
	if len(denied.Result().Cookies()) != 0 {
		t.Fatal("inaccessible repair job issued a session")
	}
	owned := get("/jobs/"+plan, session)
	expect(owned, 200)
	if len(owned.Result().Cookies()) != 0 || !strings.Contains(owned.Header().Get("Content-Type"), "text/html") {
		t.Fatal("owned repair job did not preserve its document session")
	}
	expect(post("preview", other, url.Values{"job": {plan}}), 409)
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("GET/plan mutated catalogue")
	}
	repairAbsent(t, path)
	preview := queued(post("preview", session, url.Values{"job": {plan}}))
	pv := run(preview)
	if pv.report.Mode != "missing-replacement" || pv.report.Candidate == catalogueDigest(original) || pv.report.Token == "" {
		t.Fatal("wrong preview")
	}
	page := get("/jobs/"+preview, session)
	expect(page, 200)
	for _, s := range []string{"Not an exact restoration", "Confirm replacement", pv.report.Candidate, catalogueDigest(original)} {
		if !strings.Contains(page.Body.String(), s) {
			t.Fatalf("report lacks %s", s)
		}
	}
	for _, s := range []string{pv.report.Token, item.Enclosure.URL, "synthetic-private-value"} {
		if strings.Contains(page.Body.String(), s) {
			t.Fatal("private candidate information exposed")
		}
	}
	expect(post("confirm", other, url.Values{"job": {preview}, "mode": {pv.report.Mode}, "confirm": {"yes"}}), 409)
	expect(post("confirm", session, url.Values{"job": {preview}, "mode": {"missing-exact"}, "confirm": {"yes"}}), 409)
	expect(post("confirm", session, url.Values{"job": {preview}, "mode": {pv.report.Mode}}), 409)
	repairAbsent(t, path)
	confirmation := queued(post("confirm", session, url.Values{"job": {preview}, "mode": {pv.report.Mode}, "confirm": {"yes"}}))
	expect(request(h, postRequest("/jobs/"+confirmation+"/cancel", other, nil)), 404)
	expect(request(h, postRequest("/jobs/"+confirmation+"/cancel", session, nil)), 409)
	repairAbsent(t, path)
	if v := run(confirmation); v.report.Status != "replaced" {
		t.Fatal(v.report.Status)
	}
	catalogueCount(t, r.catalogue, "repair_history", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
	expect(post("confirm", session, url.Values{"job": {preview}, "mode": {pv.report.Mode}, "confirm": {"yes"}}), 409)
	if status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, episode, maxEpisodeBytes); e != nil || status != "verified" {
		t.Fatalf("replacement verification: %v %v", status, e)
	}
	if get("/jobs/"+confirmation, session).Code != http.StatusOK {
		t.Fatal("missing confirmation status")
	}
}
