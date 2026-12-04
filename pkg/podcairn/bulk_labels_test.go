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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func testAdminLabels(t *testing.T, c *catalogue, podcast string) []adminLabel {
	t.Helper()
	var labels []adminLabel
	catMust(t, c.read(context.Background(), func(q *sql.Conn) error {
		var e error
		labels, e = labelsQuery(context.Background(), q, podcast)
		return e
	}))
	return labels
}
func labelFixtureArchives(t *testing.T, c *catalogue, first, last int) {
	t.Helper()
	catMust(t, c.write(context.Background(), func(tx *sql.Tx) error {
		for i := first; i <= last; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("synthetic-archive-%03d", i)
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, "https://example.invalid/"+folder, folder); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
		}
		return nil
	}))
}
func testBulkTarget(t *testing.T, c *catalogue, id string) bulkTarget {
	t.Helper()
	m, e := loadCatalogueMeta(context.Background(), c, id)
	catMust(t, e)
	return bulkTarget{id, m.Generation, m.SourceGeneration}
}
func testDocument(t *testing.T, h http.Handler, s testSession, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := protectedRequest("GET", path, nil)
	r.AddCookie(s.cookie)
	return request(h, r)
}

func TestAdminLabelsManagementAndFilters(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	labelFixtureArchives(t, c, 3, 3)
	other := fmt.Sprintf("%032x", 3)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	before, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	post := func(path string, form url.Values, want int) {
		t.Helper()
		w := request(h, postRequest(path, s, form))
		if w.Code != want {
			t.Fatalf("label form status %d want %d: %s", w.Code, want, w.Body.String())
		}
	}
	create := func(name string, want int) { post("/labels", url.Values{"action": {"create"}, "name": {name}}, want) }
	create("  Zürich & <script>  ", 303)
	create("zÜRICH & <script>", 409)
	create("History", 303)
	create("bad\u202econtrol", 409)
	create(strings.Repeat("a", 65), 409)
	create("   ", 409)
	labels := testAdminLabels(t, c, "")
	if len(labels) != 2 || labels[1].Name != "Zürich & <script>" {
		t.Fatal(labels)
	}
	one, two := labels[0].ID, labels[1].ID
	page := testDocument(t, h, s, "/labels")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Zürich &amp; &lt;script&gt;") || strings.Contains(page.Body.String(), "Zürich & <script>") {
		t.Fatal("label escaping", page.Code)
	}
	path := "/podcasts/" + publicID(testPodcastID) + "/labels"
	post(path, url.Values{"action": {"assign"}, "label": {one, two}}, 303)
	post(path, url.Values{"action": {"assign"}, "label": {two}}, 409) // stale assignment set must not erase a concurrent edit
	post(path, url.Values{"action": {"assign"}, "old": {one, two}, "label": {one, one}}, 409)
	post(path, url.Values{"action": {"assign"}, "old": {one, two}, "label": {one, strings.Repeat("f", 32)}}, 409)
	if got := testAdminLabels(t, c, testPodcastID); len(got) != 2 {
		t.Fatal("failed update changed assignments", got)
	}
	for _, route := range []string{"/?label=" + one, "/explorer?label=" + one, "/problems?label=" + one, "/bulk?label=" + one, path} {
		w := testDocument(t, h, s, route)
		if w.Code != 200 {
			t.Fatal(route, w.Code, w.Body.String())
		}
	}
	w := testDocument(t, h, s, "/?label="+one)
	if !strings.Contains(w.Body.String(), `data-podcast="`+publicID(testPodcastID)+`"`) || strings.Contains(w.Body.String(), `data-podcast="`+publicID(other)+`"`) {
		t.Fatal("label home scope")
	}
	w = testDocument(t, h, s, "/?label=unlabelled")
	if strings.Contains(w.Body.String(), `data-podcast="`+publicID(testPodcastID)+`"`) || !strings.Contains(w.Body.String(), `data-podcast="`+publicID(other)+`"`) {
		t.Fatal("unlabelled scope")
	}
	for _, tc := range []struct {
		label string
		want  int
	}{{one, 1}, {two, 1}, {"unlabelled", 0}} {
		f, e := parseExplorer(url.Values{"label": {tc.label}})
		catMust(t, e)
		v, e := readArchiveExplorer(ctx, c, f)
		catMust(t, e)
		if v.Total != tc.want {
			t.Fatal("label explorer", v.Total, tc.want)
		}
	}
	problems, e := readProblemOverview(ctx, app, "", "", one)
	catMust(t, e)
	if problems.Total != 1 {
		t.Fatal("label problem counts", problems.Total)
	}
	bulk, e := readBulkPage(ctx, c, bulkState{}, one, "")
	catMust(t, e)
	if len(bulk.Rows) != 1 || bulk.Rows[0].ID != testPodcastID {
		t.Fatal("label bulk scope", bulk.Rows)
	}
	post("/labels", url.Values{"action": {"rename"}, "id": {two}, "name": {"History"}}, 409)
	post("/labels", url.Values{"action": {"rename"}, "id": {two}, "name": {"Music"}}, 303)
	post("/labels", url.Values{"action": {"remove"}, "id": {one}}, 303)
	if got := testAdminLabels(t, c, testPodcastID); len(got) != 1 || got[0].ID != two || got[0].Name != "Music" {
		t.Fatal(got)
	}
	after, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	if before.Generation != after.Generation || before.SourceGeneration != after.SourceGeneration || before.FeedURL != after.FeedURL || before.Title != after.Title || before.Paused != after.Paused {
		t.Fatal("label changed publisher or acquisition state")
	}
	catMust(t, editCatalogueMeta(ctx, app.Roots, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	w = testDocument(t, h, s, "/?label="+two)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Unsubscribed archives") {
		t.Fatal("retired archive label lost")
	}
	catMust(t, setAdminLabels(ctx, c, other, nil, []string{two}))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`DELETE FROM folder_claims WHERE podcast_id=?`, other); e != nil {
			return e
		}
		_, e := tx.Exec(`DELETE FROM podcasts WHERE podcast_id=?`, other)
		return e
	}))
	catalogueCount(t, c, "admin_label_assignments", 1)
	if w = request(h, protectedRequest("GET", "/labels", nil)); w.Code != 200 {
		t.Fatal("authenticated labels document unavailable", w.Code)
	} // test helper supplies management Basic credentials
	bad := postRequest(path, testSession{s.cookie, "wrong"}, url.Values{"action": {"assign"}, "old": {two}})
	if w = request(h, bad); w.Code != 403 {
		t.Fatal("label CSRF accepted")
	}
}

func TestAdminLabelsBackupAndBounds(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	// Real constraints: use one transaction to populate the complete allowed set.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < adminLabelLimit; i++ {
			name := fmt.Sprintf("Synthetic label %03d", i)
			if _, e := tx.Exec(`INSERT INTO admin_labels VALUES(?,?,?)`, fmt.Sprintf("%032x", i+1), name, strings.ToLower(name)); e != nil {
				return e
			}
		}
		return nil
	}))
	if e := mutateAdminLabel(ctx, c, "create", "", "Beyond limit"); e == nil {
		t.Fatal("label limit bypass")
	}
	labels := testAdminLabels(t, c, "")
	var chosen []string
	for _, l := range labels[:adminAssignmentLimit] {
		chosen = append(chosen, l.ID)
	}
	catMust(t, setAdminLabels(ctx, c, testPodcastID, nil, chosen))
	tooMany := append(slices.Clone(chosen), labels[adminAssignmentLimit].ID)
	if e := setAdminLabels(ctx, c, testPodcastID, chosen, tooMany); e == nil {
		t.Fatal("assignment limit bypass")
	}
	if e := c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO admin_label_assignments VALUES(?,?)`, testPodcastID, labels[adminAssignmentLimit].ID)
		return e
	}); e == nil {
		t.Fatal("database assignment limit bypass")
	}
	var logical bytes.Buffer
	catMust(t, exportLogical(ctx, c, &logical))
	catMust(t, r.Close())
	// Actual stopped-writer restart plus both physical and logical full backup restore.
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "admin_labels", adminLabelLimit)
	catalogueCount(t, r.catalogue, "admin_label_assignments", adminAssignmentLimit)
	catMust(t, r.Close())
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, mode := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical-%t", mode), func(t *testing.T) {
			dst := cfg
			tmp := t.TempDir()
			dst.ConfigDir = privateTestDir(t, filepath.Join(tmp, "config"))
			dst.MediaDir = testRestoreMediaDir(t, filepath.Join(tmp, "media"), dst.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, mode))
			rest, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			defer rest.Close()
			var restored bytes.Buffer
			catMust(t, exportLogical(ctx, rest.catalogue, &restored))
			if !bytes.Equal(logical.Bytes(), restored.Bytes()) {
				t.Fatal("backup catalogue identity/labels changed")
			}
			catMust(t, rest.catalogue.fullIntegrity(ctx))
		})
	}
	// Forged normalization in a portable record must fail before committing.
	d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(base, "bad")))
	catMust(t, e)
	defer d.Close()
	bad, e := initCatalogue(ctx, d, r.id, r.permissions)
	catMust(t, e)
	defer bad.Close()
	changed := bytes.Replace(logical.Bytes(), []byte(`"synthetic label 000"`), []byte(`"wrong normalization"`), 1)
	if bytes.Equal(changed, logical.Bytes()) || importLogical(ctx, bad, bytes.NewReader(changed)) == nil {
		t.Fatal("invalid normalization imported")
	}
	catalogueCount(t, bad, "admin_labels", 0)
}

func TestBulkManagementSelectionAndOutcomes(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	labelFixtureArchives(t, c, 3, 68)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	otherSession := sessionFor(t, g)
	id := func(n int) string { return fmt.Sprintf("%032x", n) }
	first, second, stale := testBulkTarget(t, c, testPodcastID), testBulkTarget(t, c, id(68)), testBulkTarget(t, c, id(67))
	missing := bulkTarget{strings.Repeat("f", 32), 0, 0}
	catMust(t, editCatalogueMeta(ctx, app.Roots, id(66), func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	retired := testBulkTarget(t, c, id(66))
	catMust(t, editCatalogueMeta(ctx, app.Roots, id(65), func(m *PodcastMeta) bool { m.Paused = true; return true }))
	paused := testBulkTarget(t, c, id(65))
	state := func() bulkState { t.Helper(); v, e := app.bulk.read(s.token); catMust(t, e); return v }
	post := func(op string, form url.Values, want int) {
		t.Helper()
		if form == nil {
			form = url.Values{}
		}
		form.Set("operation", op)
		form.Set("revision", state().Revision)
		w := request(h, postRequest("/bulk", s, form))
		if w.Code != want {
			t.Fatalf("bulk %s status %d want %d: %s", op, w.Code, want, w.Body.String())
		}
	}
	page, e := readBulkPage(ctx, c, state(), "", "")
	catMust(t, e)
	if len(page.Rows) != 64 || page.Next == "" {
		t.Fatal("first bulk page", len(page.Rows), page.Next)
	}
	post("add", url.Values{"target": {first.encoded(), first.encoded()}}, 303)
	if len(state().Targets) != 1 {
		t.Fatal("duplicate selection")
	}
	next, e := url.Parse(page.Next)
	catMust(t, e)
	w := testDocument(t, h, s, page.Next)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Selected (1)") || !strings.Contains(w.Body.String(), second.encoded()) {
		t.Fatal("selection not retained across pages", w.Code)
	}
	post("add", url.Values{"after": {next.Query().Get("after")}, "target": {second.encoded(), stale.encoded(), missing.encoded(), retired.encoded(), paused.encoded()}}, 303)
	if len(state().Targets) != 6 {
		t.Fatal("explicit selection lost", state().Targets)
	}
	if w := testDocument(t, h, otherSession, "/bulk"); w.Code != 200 || !strings.Contains(w.Body.String(), "Selected (0)") {
		t.Fatal("session isolation")
	}
	old := state().Revision
	post("preview", url.Values{"action": {"refresh"}}, 303)
	p := state()
	if !p.Preview || len(p.Results) != 6 || len(app.scheduler.queue) != 0 {
		t.Fatal("preview scheduled work")
	}
	if p.Results[3].Outcome == "Eligible" || p.Results[4].Outcome == "Eligible" || p.Results[5].Outcome == "Eligible" {
		t.Fatal("ineligible preview", p.Results)
	}
	// Change selected settings after preview; the exact proposed refresh must not execute.
	catMust(t, editCatalogueMeta(ctx, app.Roots, stale.ID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	if w := request(h, postRequest("/bulk", s, url.Values{"operation": {"apply"}, "revision": {old}})); w.Code != 409 {
		t.Fatal("stale preview applied")
	}
	// Saturate all but one of the real queue slots with distinct synthetic jobs.
	jobs := make([]schedulerJob, maxQueuedJobs-1)
	for i := range jobs {
		jobs[i] = schedulerJob{kind: "add", locator: fmt.Sprintf("https://example.invalid/queued-%d", i)}
	}
	_, e = app.scheduler.enqueue(jobs)
	catMust(t, e)
	rev := state().Revision
	post("apply", nil, 303)
	v := state()
	if v.Preview || v.Running || len(v.Results) != 6 || len(app.scheduler.queue) != maxQueuedJobs {
		t.Fatal("batch results missing", v)
	}
	if v.Results[0].Job == "" || v.Results[1].Job != "" || !strings.Contains(v.Results[1].Outcome, "capacity") || !strings.Contains(v.Results[2].Outcome, "changed") {
		t.Fatal("partial admission not reported", v.Results)
	}
	if w := request(h, postRequest("/bulk", s, url.Values{"operation": {"apply"}, "revision": {rev}})); w.Code != 409 {
		t.Fatal("confirmed batch replayed")
	}
	if w := testDocument(t, h, s, "/bulk"); w.Code != 200 || !strings.Contains(w.Body.String(), "queued") || !strings.Contains(w.Body.String(), "Not admitted: scheduler capacity") {
		t.Fatal("per-target outcomes missing", w.Code)
	}
	// Release one real queue slot; reselect the unadmitted target and retry.
	job, ok := app.scheduler.pop()
	if !ok {
		t.Fatal("queue empty")
	}
	app.scheduler.finish(job, "cancelled")
	post("add", url.Values{"target": {second.encoded()}}, 303)
	post("preview", url.Values{"action": {"verify"}}, 303)
	post("apply", nil, 303)
	v = state()
	if len(v.Results) != 1 || v.Results[0].Job == "" {
		t.Fatal("retry not admitted", v.Results)
	}
	// A matching existing verify is coalesced even when the queue is full.
	existing := v.Results[0].Job
	post("add", url.Values{"target": {second.encoded()}}, 303)
	post("preview", url.Values{"action": {"verify"}}, 303)
	post("apply", nil, 303)
	if v = state(); v.Results[0].Job != existing {
		t.Fatal("duplicate work not coalesced")
	}
	// Settings actions never toggle already-correct targets or queue work.
	for _, a := range []string{"pause", "resume"} {
		target := testBulkTarget(t, c, testPodcastID)
		post("add", url.Values{"target": {target.encoded(), retired.encoded()}}, 303)
		post("preview", url.Values{"action": {a}}, 303)
		post("apply", nil, 303)
		v = state()
		if v.Results[0].Outcome != "Settings saved" || v.Results[1].Outcome == "Settings saved" {
			t.Fatal("bulk settings outcomes", v.Results)
		}
		m, e := loadCatalogueMeta(ctx, c, testPodcastID)
		catMust(t, e)
		if m.Paused != (a == "pause") {
			t.Fatal("incorrect pause state")
		}
	}
	if len(app.scheduler.queue) != maxQueuedJobs {
		t.Fatal("settings actions changed queue")
	}
	// Native current evidence verification remains scoped to the immutable archive.
	for {
		j, ok := app.scheduler.pop()
		if !ok {
			t.Fatal("verify lost")
		}
		if j.id == existing {
			if app.scheduler.jobStatus(existing) != "running" {
				t.Fatal("running status missing")
			}
			app.scheduler.runJob(j)
			break
		}
		app.scheduler.finish(j, "cancelled")
	}
	if got := app.scheduler.jobStatus(existing); got != "complete" {
		t.Fatal("actual verification outcome", got)
	}
	// No bulk deletion action or malformed/over-limit target list.
	post("add", url.Values{"target": {first.encoded()}}, 303)
	post("preview", url.Values{"action": {"delete"}}, 400)
	if len(state().Targets) != 1 {
		t.Fatal("invalid action changed selection")
	}
}

func TestBulkSessionBoundsAndConcurrentConfirmation(t *testing.T) {
	var s bulkSessions
	v, e := s.replace("synthetic-session", "", bulkState{Targets: []bulkTarget{{testPodcastID, 0, 0}}, Preview: true})
	catMust(t, e)
	var wg sync.WaitGroup
	results := make(chan bulkState, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, e := s.replace("synthetic-session", v.Revision, bulkState{Running: true})
			if e == nil {
				results <- p
			} else if !errors.Is(e, errManagementChanged) {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	close(results)
	if len(results) != 1 {
		t.Fatal("concurrent confirmation not single-use", len(results))
	}
	catMust(t, s.complete("synthetic-session", <-results))
	for i := 1; i < bulkSessionLimit; i++ {
		_, e = s.replace(fmt.Sprintf("session-%d", i), "", bulkState{})
		catMust(t, e)
	}
	if _, e = s.replace("overflow", "", bulkState{}); !errors.Is(e, errQueueBusy) {
		t.Fatal("session bound", e)
	}
	old, e := s.read("synthetic-session")
	catMust(t, e)
	if _, e = s.replace("synthetic-session", old.Revision, bulkState{Targets: make([]bulkTarget, bulkTargetLimit+1)}); !errors.Is(e, errSettings) {
		t.Fatal("target bound", e)
	}
	s.mu.Lock()
	for k, p := range s.states {
		p.Expires = time.Now().Add(-time.Second)
		s.states[k] = p
	}
	s.mu.Unlock()
	if _, e = s.replace("overflow", "", bulkState{}); e != nil {
		t.Fatal("expired sessions retained", e)
	}
}

func TestAdminLabelsDeletionCascade(t *testing.T) {
	ctx := context.Background()
	r, _, _, id, gen := deletionFixture(t)
	c := r.catalogue
	catMust(t, mutateAdminLabel(ctx, c, "create", "", "Private test grouping"))
	l := testAdminLabels(t, c, "")[0]
	catMust(t, setAdminLabels(ctx, c, id, nil, []string{l.ID}))
	m, e := loadCatalogueMeta(ctx, c, id)
	catMust(t, e)
	if m.Generation != gen || !m.Retired {
		t.Fatal("label altered retirement")
	}
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	m, e = loadCatalogueMeta(ctx, c, id)
	catMust(t, e)
	target := bulkTarget{id, m.Generation, m.SourceGeneration}
	for _, a := range []string{"verify", "refresh", "pause", "resume"} {
		if bulkEligible(m, target, a) == "" {
			t.Fatal("deleting target allowed", a)
		}
	}
	done, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !done {
		t.Fatal("deletion incomplete")
	}
	catalogueCount(t, c, "admin_label_assignments", 0)
	catalogueCount(t, c, "admin_labels", 1)
}

func TestAdminLabelsOPMLUnchangedAndObserver(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO rss_global VALUES(1,?)`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO rss_podcasts VALUES(?,?)`, testPodcastID, testPodcastID)
		return e
	}))
	export := func(origin string) []byte {
		t.Helper()
		s, e := stageCatalogueOPML(ctx, c, origin)
		catMust(t, e)
		defer s.close()
		rd, e := s.reader()
		catMust(t, e)
		b, e := io.ReadAll(rd)
		catMust(t, e)
		return b
	}
	source, archive := export(""), export("https://archive.invalid")
	epoch := func() *byte {
		var p *byte
		catMust(t, c.read(ctx, func(*sql.Conn) error { p = c.opmlEpoch; return nil }))
		return p
	}
	release := c.beginOPMLCapture()
	defer release()
	before := epoch()
	catMust(t, mutateAdminLabel(ctx, c, "create", "", "Synthetic private group"))
	l := testAdminLabels(t, c, "")[0]
	catMust(t, setAdminLabels(ctx, c, testPodcastID, nil, []string{l.ID}))
	catMust(t, mutateAdminLabel(ctx, c, "rename", l.ID, "Synthetic other group"))
	if before != epoch() {
		t.Fatal("private grouping invalidated export")
	}
	if !bytes.Equal(source, export("")) || !bytes.Equal(archive, export("https://archive.invalid")) {
		t.Fatal("labels changed export bytes")
	}
	rollback := errors.New("synthetic rollback")
	if e := c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE admin_labels SET name='Rolled back',name_key='rolled back' WHERE label_id=?`, l.ID); e != nil {
			return e
		}
		return rollback
	}); !errors.Is(e, rollback) {
		t.Fatal("rollback failed", e)
	}
	if before != epoch() || testAdminLabels(t, c, "")[0].Name != "Synthetic other group" {
		t.Fatal("rollback changed label or epoch")
	}
	// Observer must still detect trigger-induced relevant writes.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`CREATE TRIGGER synthetic_label_effect AFTER UPDATE ON admin_labels BEGIN UPDATE podcasts SET title='Changed publisher' WHERE podcast_id='` + testPodcastID + `'; END`)
		return e
	}))
	before = epoch()
	catMust(t, mutateAdminLabel(ctx, c, "rename", l.ID, "Synthetic trigger test"))
	if before == epoch() {
		t.Fatal("relevant trigger hidden by label exemption")
	}
}

func TestBulkLabelSelectionScale(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	labelFixtureArchives(t, c, 3, 204)
	catMust(t, mutateAdminLabel(ctx, c, "create", "", "Synthetic scale group"))
	label := testAdminLabels(t, c, "")[0]
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO admin_label_assignments(podcast_id,label_id) SELECT podcast_id,? FROM podcasts WHERE podcast_id>=? AND podcast_id<=?`, label.ID, fmt.Sprintf("%032x", 3), fmt.Sprintf("%032x", 204))
		return e
	}))
	g := testGate(t, app)
	h := g.middleware(app.routes())
	sess := sessionFor(t, g)
	state := func() bulkState { t.Helper(); s, e := app.bulk.read(sess.token); catMust(t, e); return s }
	cursor := ""
	seen := map[string]bool{}
	for {
		page, e := readBulkPage(ctx, c, state(), label.ID, cursor)
		catMust(t, e)
		vals := url.Values{"operation": {"add"}, "revision": {state().Revision}, "label": {label.ID}, "after": {cursor}}
		for _, r := range page.Rows {
			if seen[r.ID] {
				t.Fatal("duplicate page row")
			}
			seen[r.ID] = true
			vals.Add("target", r.Value)
		}
		if len(state().Targets)+len(page.Rows) > bulkTargetLimit {
			old := state()
			w := request(h, postRequest("/bulk", sess, vals))
			if w.Code != 409 || state().Revision != old.Revision || len(state().Targets) != len(old.Targets) {
				t.Fatal("partial over-limit selection", w.Code)
			}
			vals["target"] = vals["target"][:bulkTargetLimit-len(old.Targets)]
		}
		if len(vals["target"]) > 0 {
			if w := request(h, postRequest("/bulk", sess, vals)); w.Code != 303 {
				t.Fatal("selection admission", w.Code)
			}
		}
		if page.Next == "" {
			break
		}
		u, e := url.Parse(page.Next)
		catMust(t, e)
		cursor = u.Query().Get("after")
	}
	if len(seen) != 202 || len(state().Targets) != bulkTargetLimit {
		t.Fatal("incomplete labelled selection", len(seen), len(state().Targets))
	}
	unlabelled, e := readBulkPage(ctx, c, state(), "unlabelled", "")
	catMust(t, e)
	if len(unlabelled.Selected) != bulkTargetLimit || len(unlabelled.Rows) != 1 {
		t.Fatal("selection lost across label filter", len(unlabelled.Rows))
	}
}
