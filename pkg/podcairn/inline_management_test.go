package podcairn

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func inlinePost(h http.Handler, path string, session testSession, v url.Values) *httptest.ResponseRecorder {
	r := postRequest(path, session, v)
	r.Header.Set("Accept", "application/json")
	return request(h, r)
}
func inlineGet(h http.Handler, path string) *httptest.ResponseRecorder {
	r := protectedRequest("GET", path, nil)
	r.Header.Set("Accept", "application/json")
	return request(h, r)
}
func inlineReply(t *testing.T, w *httptest.ResponseRecorder, status int) managementReply {
	t.Helper()
	if w.Code != status || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Referrer-Policy") != "no-referrer" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("unexpected JSON response status=%d type=%s", w.Code, w.Header().Get("Content-Type"))
	}
	var r managementReply
	catMust(t, json.Unmarshal(w.Body.Bytes(), &r))
	return r
}
func TestInlineManagementResponses(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	base := "/podcasts/" + publicID(testPodcastID)
	for _, a := range []string{"refresh", "verify"} {
		p := inlineReply(t, inlinePost(h, base+"/"+a, s, nil), 202)
		if len(p.Jobs) != 1 || p.Kind != a || !validRootBinding(p.Jobs[0]) {
			t.Fatal("invalid job admission")
		}
		q := inlineReply(t, inlineGet(h, "/jobs/"+p.Jobs[0]), 200)
		if q.State != "queued" || q.Cancellable != (a == "verify") {
			t.Fatalf("wrong status %+v", q)
		}
		if a == "verify" {
			if q := inlineReply(t, inlinePost(h, "/jobs/"+p.Jobs[0]+"/cancel", s, nil), 200); q.State != "saved" {
				t.Fatal(q)
			}
			if q := inlineReply(t, inlineGet(h, "/jobs/"+p.Jobs[0]), 200); q.State != "cancelled" || q.Cancellable {
				t.Fatal(q)
			}
		}
	}
	for _, a := range []string{"pause", "pause", "resume", "resume", "unsubscribe", "resubscribe"} {
		if q := inlineReply(t, inlinePost(h, base+"/"+a, s, currentPauseForm(t, app.Roots.catalogue, testPodcastID, url.Values{"from": {"home"}})), 200); q.State != "saved" || q.Back != "/" {
			t.Fatal(q)
		}
	}
	// Content negotiation does not weaken existing protected-route middleware.
	denied := postRequest(base+"/verify", s, nil)
	denied.Header.Set("Accept", "application/json")
	denied.Header.Set("Origin", "https://foreign.invalid")
	if w := request(h, denied); w.Code != 403 {
		t.Fatal("foreign origin accepted")
	}
	if w := inlinePost(h, base+"/verify", testSession{s.cookie, "wrong"}, nil); w.Code != 403 {
		t.Fatal("wrong token accepted")
	}
	missing := protectedRequest("POST", base+"/verify", nil)
	missing.Header.Set("Accept", "application/json")
	if w := request(h, missing); w.Code != 403 {
		t.Fatal("missing session accepted")
	}
	w := inlinePost(h, "/podcasts", s, url.Values{"url": {"https://new.invalid/feed?key=synthetic-private-locator"}})
	if strings.Contains(w.Body.String(), "synthetic-private-locator") {
		t.Fatal("locator exposed")
	}
	p := inlineReply(t, w, 202)
	if p.Kind != "add" || len(p.Jobs) != 1 {
		t.Fatal(p)
	}
	// The feed check, the verification and one check for the resumed podcast.
	if len(app.scheduler.queue) != 3 {
		t.Fatalf("unexpected queue length %d", len(app.scheduler.queue))
	}
	// Native non-JavaScript form stays on the landing page for pause.
	w = request(h, postRequest(base+"/pause", s, currentPauseForm(t, app.Roots.catalogue, testPodcastID, url.Values{"from": {"home"}})))
	if w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatal("home pause navigated away")
	}
}

func TestDirectDeletionConfirmation(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, _ := deletionFixture(t)
	r.catalogue.requestWait = time.Second // the length of the wait is not the subject
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { return setRetirement(m, false) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: newCheckedClient(ctx), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	base := "/podcasts/" + publicID(id)
	w := request(h, protectedRequest("GET", base, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<summary>Unsubscribe<span>Files stay</span>") || !strings.Contains(w.Body.String(), `value="retire-delete"`) || !strings.Contains(w.Body.String(), `Catalogue version `+strconv.Itoa(catalogueVersion)) {
		t.Fatal("active confirmation unavailable")
	}
	values := url.Values{"confirm": {"DELETE"}, "mode": {"retire-delete"}, "generation": {strconv.FormatUint(m.Generation, 10)}, "owned": {"2"}}
	if e = beginConfirmedDeletion(ctx, r, id, m.Generation-1, 2, true); !errors.Is(e, errSettings) {
		t.Fatal("stale approval accepted", e)
	}
	if e = beginConfirmedDeletion(ctx, r, id, m.Generation, 1, true); !errors.Is(e, errSettings) {
		t.Fatal("wrong owned count accepted", e)
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	foreign := filepath.Join(media, folder, "unowned.txt")
	catMust(t, os.WriteFile(foreign, []byte("keep"), 0600))
	if e = beginConfirmedDeletion(ctx, r, id, m.Generation, 2, true); e == nil {
		t.Fatal("unknown accepted")
	}
	unchanged, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if unchanged.Retired || unchanged.Paused || unchanged.Generation != m.Generation {
		t.Fatal("failed plan retired subscription")
	}
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
	catMust(t, os.Remove(foreign))
	values.Set("confirm", "wrong")
	if w := inlinePost(h, base+"/delete", s, values); w.Code != 400 {
		t.Fatal("confirmation absent accepted")
	}
	values.Set("confirm", "DELETE")
	wrong := postRequest(base+"/delete", s, values)
	wrong.Header.Set("Accept", "application/json")
	wrong.Header.Set("Origin", "https://other.invalid")
	if w := request(h, wrong); w.Code != 403 {
		t.Fatal("cross origin deletion accepted")
	}
	p := inlineReply(t, inlinePost(h, base+"/delete", s, values), 202)
	if p.Kind != "delete" || len(p.Jobs) != 1 {
		t.Fatal(p)
	}
	job, ok := app.scheduler.pop()
	if !ok || !job.deleteRetire || job.generation != m.Generation || job.deleteOwned != 2 {
		t.Fatal("lost confirmation scope")
	}
	// Exercise journal durability independently of the scheduler's first pass.
	catMust(t, beginConfirmedDeletion(ctx, r, id, job.generation, job.deleteOwned, job.deleteRetire))
	updated, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if !updated.Retired || !updated.Paused || !updated.Deleting || updated.Generation != m.Generation+1 {
		t.Fatal("retirement and journal not atomic")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	app.scheduler.finish(job, "confirmed; deletion continues in bounded passes")
	if q := inlineReply(t, inlineGet(h, "/jobs/"+job.id), 200); !strings.HasPrefix(q.State, "Deletion in progress") || q.Cancellable {
		t.Fatal(q)
	}
	// A busy read is an unavailable observation, not the end of the job.
	// Keep the catalogue lock held across each request to exercise the real
	// immediate-admission failure rather than manufacturing a job state.
	path := "/jobs/" + job.id
	accepted := []string{"application/json", "text/html", "text/plain", "application/json"}
	replies := make([]*httptest.ResponseRecorder, len(accepted))
	var wait sync.WaitGroup
	r.catalogue.mu.Lock()
	for i, accept := range accepted {
		req := protectedRequest("GET", path, nil)
		req.Header.Set("Accept", accept)
		wait.Go(func() { replies[i] = request(h, req) })
	}
	wait.Wait()
	r.catalogue.mu.Unlock()
	for i, w := range replies {
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Deletion status unavailable") || !strings.Contains(w.Header().Get("Vary"), "Accept") || w.Header().Get("Referrer-Policy") != "no-referrer" || len(w.Result().Cookies()) != 0 {
			t.Fatalf("busy status for %s: status=%d policy=%s cookies=%d", accepted[i], w.Code, w.Header().Get("Referrer-Policy"), len(w.Result().Cookies()))
		}
	}
	if q := inlineReply(t, inlineGet(h, path), 200); q.State != "Deletion in progress — 0 of 3 files removed" {
		t.Fatal(q)
	}

	interrupted := errors.New("synthetic interruption")
	done, e := processDeletion(ctx, r, id, func(step string) error {
		if step == "deletion-unlinked" {
			return interrupted
		}
		return nil
	})
	if done || !errors.Is(e, interrupted) {
		t.Fatal("interruption not retained", e)
	}
	done, e = processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("deletion not finished")
	}
	if q := inlineReply(t, inlineGet(h, "/jobs/"+job.id), 200); q.State != "complete" {
		t.Fatal(q)
	}
	catalogueCount(t, r.catalogue, "podcasts", 0)
	catalogueCount(t, r.catalogue, "deletion_intents", 0)
	if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
		t.Fatal("deleted podcast directory remains", e)
	}
}

func TestDeletionEligibilityExplanation(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	check := func(held bool, want string) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			reason, e := deletionEligibility(ctx, q, id, held)
			if e == nil && (want == "" && reason != "" || want != "" && !strings.Contains(reason, want)) {
				t.Fatalf("reason=%q want=%q", reason, want)
			}
			return e
		}))
	}
	check(true, "Archive held")
	check(false, "")
	// The metadata-only eligibility hint must not qualify unproven artwork.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM artwork_evidence WHERE podcast_id=?`, id)
		return e
	}))
	check(false, "artwork lacks recorded digest evidence")
}

// A readable terminal hold is different from an unavailable status; it must
// not be reported as retryable or complete. A remaining row without a journal
// is also unknown, not successful finalization.
func TestDeletionJobTerminalStatus(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, gen := deletionFixture(t)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: newCheckedClient(ctx), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	h := testGate(t, app).middleware(app.routes())
	_, e := app.scheduler.enqueue([]schedulerJob{{kind: "delete", podcastID: id, generation: gen, deleteOwned: 2}})
	catMust(t, e)
	job, ok := app.scheduler.pop()
	if !ok {
		t.Fatal("missing job")
	}
	// An anomalous remaining row with no journal cannot prove completion.
	app.scheduler.finish(job, "deletion incomplete; inspect unsubscribed archive")
	path := "/jobs/" + job.id
	if q := inlineReply(t, inlineGet(h, path), 200); !strings.HasPrefix(q.State, "Deletion status unknown") || q.Cancellable {
		t.Fatal(q)
	}
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	plan, e := loadDeletionPlan(ctx, r.catalogue, id)
	catMust(t, e)
	defer plan.close()
	var name string
	catMust(t, plan.index.QueryRowContext(ctx, `SELECT name FROM planned ORDER BY key LIMIT 1`).Scan(&name))
	file := filepath.Join(media, plan.folder, name)
	b, e := os.ReadFile(file)
	catMust(t, e)
	b[0] ^= 1
	catMust(t, os.WriteFile(file, b, 0640))
	done, e := processDeletion(ctx, r, id, nil)
	if done || !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("changed file not held", e)
	}
	if q := inlineReply(t, inlineGet(h, path), 200); !strings.HasPrefix(q.State, "Deletion held — 0 of 3 files removed") || q.Cancellable {
		t.Fatal(q)
	}
	catMust(t, plan.each(ctx, true, func(f deletionFile) error { _, e := os.Stat(filepath.Join(media, plan.folder, f.name)); return e }))
}
