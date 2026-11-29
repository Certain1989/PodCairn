package podcairn

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// Match the browser's synthetic refresh and direct deletion sequence. The
// public labels are intentionally redacted when a numeric locator component
// appears in the episode title. Dates and status remain useful identifiers.
func TestInlineRefreshView(t *testing.T) {
	ctx := context.Background()
	r, _, _, _, _, _, _ := upstreamRepairFixture(t)
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(anchorDir(r.media)))
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	path := "/podcasts/" + publicID(id)
	before, e := summarizeCatalogue(ctx, r.catalogue, id, true)
	catMust(t, e)
	if len(before.rows) != 1 || before.rows[0].PubDate.Format("2006-01-02") != "2026-01-01" {
		t.Fatal("unexpected initial archive")
	}
	q := inlineReply(t, inlinePost(h, path+"/refresh", session, nil), 202)
	if q.Kind != "refresh" || len(q.Jobs) != 1 {
		t.Fatal("invalid admission")
	}
	job, ok := app.scheduler.pop()
	if !ok {
		t.Fatal("missing refresh")
	}
	count.Store(2)
	app.scheduler.runJob(job)
	state := inlineReply(t, inlineGet(h, "/jobs/"+q.Jobs[0]), 200)
	if state.State != "complete" {
		t.Fatalf("refresh state %s", state.State)
	}
	s, e := summarizeCatalogue(ctx, r.catalogue, id, true)
	catMust(t, e)
	if s.total != 2 || len(s.rows) != 2 || s.rows[0].Title != "Episode" || s.rows[0].PubDate.Format("2006-01-02") != "2026-01-02" || s.rows[0].State != "Pending" || s.rows[1].PubDate.Format("2006-01-02") != "2026-01-01" {
		t.Fatal("refresh did not add the expected redacted pending row")
	}
	w := request(h, protectedRequest("GET", path, nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "Episode 2") || !strings.Contains(body, "<td>Episode</td>") || !strings.Contains(body, "<td>2026-01-02</td>") {
		t.Fatal("privacy-aware refreshed HTML not rendered")
	}
	q = inlineReply(t, inlinePost(h, path+"/delete", session, url.Values{"confirm": {"DELETE"}, "mode": {"retire-delete"}, "generation": {strconv.FormatUint(s.meta.Generation, 10)}, "owned": {strconv.Itoa(s.archived)}}), 202)
	job, ok = app.scheduler.pop()
	if !ok {
		t.Fatal("missing delete")
	}
	app.scheduler.runJob(job)
	state = inlineReply(t, inlineGet(h, "/jobs/"+q.Jobs[0]), 200)
	if state.State != "complete" {
		t.Fatalf("delete state %s", state.State)
	}
	catalogueCount(t, r.catalogue, "podcasts", 1)
	entries, e := os.ReadDir(filepath.Join(anchorDir(r.media), folder))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("confirmed deletion retained owned media")
	}
}
