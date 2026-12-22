package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPublisherReconciliationManagement(t *testing.T) {
	ctx := t.Context()
	const old = `<rss><channel><title>Archive</title><item><guid>original</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" length="1000" type="audio/mpeg"/></item></channel></rss>`
	app, id := nativeManagementApp(t, old)
	g := testGate(t, app)
	session := sessionFor(t, g)
	other := sessionFor(t, g)
	h := g.middleware(app.routes())
	base := "/podcasts/" + publicID(id)
	current := strings.Replace(old, "<guid>original</guid>", "<guid>replacement-synthetic-secret</guid>", 1)
	requests := 0
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "example.invalid" {
			return nil, fmt.Errorf("synthetic unavailable")
		}
		return syntheticResponse(req, []byte(current), "application/rss+xml"), nil
	})
	preview := func(path string, values url.Values) string {
		w := request(h, postRequest(path, session, currentPauseForm(t, app.Roots.catalogue, id, values)))
		if w.Code != 303 {
			t.Fatalf("preview %d %s", w.Code, w.Body.String())
		}
		return w.Header().Get("Location")
	}
	get := func(path string, s testSession) *http.Request {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		return r
	}
	original, e := loadCatalogueMeta(ctx, app.Roots.catalogue, id)
	catMust(t, e)
	bad := request(h, postRequest(base+"/source", session, currentPauseForm(t, app.Roots.catalogue, id, url.Values{"url": {"https://unavailable.invalid/feed"}, "mode": {"rotate"}, "confirm": {"yes"}})))
	if bad.Code != 422 {
		t.Fatal("failed prospective source accepted", bad.Code)
	}
	path := preview(base+"/reconciliation", nil)
	w := request(h, get(path, session))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Same audio address and matching details") || strings.Contains(w.Body.String(), "replacement-synthetic-secret") || strings.Contains(w.Body.String(), "https://example.invalid/audio.mp3") {
		t.Fatal("unsafe or missing preview", w.Code, w.Body.String())
	}
	if w = request(h, get(path, other)); w.Code != 409 {
		t.Fatal("cross session preview", w.Code)
	}
	if w = request(h, postRequest(path, other, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 409 {
		t.Fatal("cross session confirmation", w.Code)
	}
	if requests != 2 {
		t.Fatal("GET or cross session confirmation contacted publisher", requests)
	}
	if w = request(h, postRequest(path, session, url.Values{"action": {"cancel"}})); w.Code != 303 {
		t.Fatal("cancel", w.Code)
	}
	after, e := loadCatalogueMeta(ctx, app.Roots.catalogue, id)
	catMust(t, e)
	if after.Generation != original.Generation || after.FeedURL != original.FeedURL {
		t.Fatal("preview or cancel mutated current authority")
	}
	path = preview(base+"/reconciliation", nil)
	current = strings.Replace(current, "Recording", "Different", 1)
	if w = request(h, postRequest(path, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 409 {
		t.Fatal("changed publisher snapshot committed", w.Code)
	}
	catalogueCount(t, app.Roots.catalogue, "publisher_identity_links", 0)
	current = strings.Replace(current, "Different", "Recording", 1)
	path = preview(base+"/source", url.Values{"url": {"https://example.invalid/new-feed"}, "mode": {"rotate"}, "confirm": {"yes"}})
	if w = request(h, postRequest(path, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 303 {
		t.Fatal("confirm", w.Code, w.Body.String())
	}
	catalogueCount(t, app.Roots.catalogue, "episodes", 1)
	catalogueCount(t, app.Roots.catalogue, "publisher_identity_links", 1)
	after, e = loadCatalogueMeta(ctx, app.Roots.catalogue, id)
	catMust(t, e)
	if after.FeedURL != "https://example.invalid/new-feed" || after.SourceGeneration != original.SourceGeneration+1 {
		t.Fatal("source not atomically adopted")
	}
	if w = request(h, postRequest(path, session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 409 {
		t.Fatal("replay", w.Code)
	}
	catMust(t, app.Roots.catalogue.fullIntegrity(ctx))
}

func TestPublisherReconciliationHeadless(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	old := `<rss><channel><title>Archive</title><item><guid>original</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" length="1000" type="audio/mpeg"/></item></channel></rss>`
	current := old
	requests := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		requests++
		return syntheticResponse(req, []byte(current), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://example.invalid/feed")
	catMust(t, e)
	_, e = setCataloguePause(ctx, r, id, true, nil)
	catMust(t, e)
	current = strings.Replace(old, "<guid>original</guid>", "<guid>new-synthetic-private-guid</guid>", 1)
	target := "https://example.invalid/prospective?token=synthetic-source-marker"
	req := localRequest{Action: "reconcile-preview", Archive: publicID(id), Locator: target}
	var out bytes.Buffer
	catMust(t, runCatalogueLocal(ctx, r, client, req, nil, &out))
	if strings.Contains(out.String(), "synthetic-private-guid") || strings.Contains(out.String(), "synthetic-source-marker") {
		t.Fatal("preview disclosure")
	}
	var preview struct {
		Token    string `json:"confirmation_token"`
		Proposed int    `json:"proposed"`
	}
	catMust(t, json.Unmarshal(out.Bytes(), &preview))
	if preview.Token == "" || preview.Proposed != 1 {
		t.Fatal("missing proposal", out.String())
	}
	req.Action = "rotate"
	req.Confirm = true
	if e = runCatalogueLocal(ctx, r, client, req, nil, io.Discard); !errors.Is(e, errSettings) {
		t.Fatal("unpreviewed rotation accepted", e)
	}
	req.Action = "reconcile-confirm"
	req.Token = "invalid-confirmation"
	beforeRequests := requests
	if e = runCatalogueLocal(ctx, r, client, req, nil, io.Discard); !errors.Is(e, errStaleReconciliation) || requests != beforeRequests {
		t.Fatal("invalid confirmation shape was not refused before fetching", e)
	}
	// Keep the independent stale-proof control: a well-formed but wrong
	// token must still be checked against the actual fresh proposal.
	req.Token = strings.Repeat("a", 64)
	if req.Token == preview.Token {
		req.Token = strings.Repeat("b", 64)
	}
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if e = runCatalogueLocal(ctx, r, client, req, nil, io.Discard); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("tampered token accepted", e)
	}
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if after.FeedURL != before.FeedURL || after.Generation != before.Generation || after.SourceGeneration != before.SourceGeneration {
		t.Fatal("tampered token changed accepted authority")
	}
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
	req.Token = preview.Token
	current = strings.Replace(current, "Recording", "Different", 1)
	if e = runCatalogueLocal(ctx, r, client, req, nil, io.Discard); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("changed snapshot accepted", e)
	}
	current = strings.Replace(current, "Different", "Recording", 1)
	catMust(t, runCatalogueLocal(ctx, r, client, req, nil, io.Discard))
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if !m.Paused || m.FeedURL != target {
		t.Fatal("explicit adoption altered pause or did not commit")
	}
	if e = runCatalogueLocal(ctx, r, client, req, nil, io.Discard); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("replay accepted", e)
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 1)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	if requests != 6 {
		t.Fatal("unexpected request count", requests)
	}
}

// A prospective redirect is private evidence even if the source change is
// refused or canceled. It must not change accepted publisher authority.
func TestReconciliationRedirectPrivacy(t *testing.T) {
	ctx := t.Context()
	const source = "https://publisher.example/current"
	const target = "https://publisher.example/prospective"
	const refused = "/refused?token=sample-prospective-refused"
	const canceled = "/final?token=sample-prospective-canceled"
	var scenario atomic.Int32
	client := redirectFeedFixture(t, ctx, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/current", "/final":
			_, _ = w.Write([]byte(referenceFixture("Ordinary collection", "")))
		case "/prospective":
			if scenario.Load() == 0 {
				w.Header().Set("Location", refused)
			} else {
				w.Header().Set("Location", canceled)
			}
			w.WriteHeader(http.StatusFound)
		case "/refused":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error("unexpected fixture path")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	r, config, media := syntheticArchive(t)
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	app := &App{Roots: r, DataDir: media, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	gate := testGate(t, app)
	session := sessionFor(t, gate)
	h := gate.middleware(app.routes())
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	preview := func() *httptest.ResponseRecorder {
		return request(h, postRequest("/podcasts/"+publicID(id)+"/source", session, currentPauseForm(t, r.catalogue, id, url.Values{"url": {target}, "mode": {"rotate"}, "confirm": {"yes"}})))
	}
	if w := preview(); w.Code != 422 || strings.Contains(w.Body.String(), "sample-prospective-refused") {
		t.Fatal("failed prospective redirect admitted or disclosed", w.Code)
	}
	scenario.Store(1)
	w := preview()
	if w.Code != 303 {
		t.Fatal("preview failed", w.Code)
	}
	path := w.Header().Get("Location")
	if w = request(h, postRequest(path, session, url.Values{"action": {"cancel"}})); w.Code != 303 {
		t.Fatal("cancel failed", w.Code)
	}
	// Exercise the offline path as well, including failure on confirmation.
	var output bytes.Buffer
	req := localRequest{Action: "reconcile-preview", Locator: target}
	catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, req, &output))
	var token struct {
		Token string `json:"confirmation_token"`
	}
	catMust(t, json.Unmarshal(output.Bytes(), &token))
	if token.Token == "" || strings.Contains(output.String(), "sample-prospective-canceled") {
		t.Fatal("invalid or unsafe headless preview")
	}
	scenario.Store(0)
	req.Action, req.Token, req.Confirm = "reconcile-confirm", token.Token, true
	if e = runLocalReconciliation(ctx, r.catalogue, client, id, req, io.Discard); e == nil {
		t.Fatal("failed headless confirmation accepted")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if after.Generation != before.Generation || after.SourceGeneration != before.SourceGeneration || after.FeedURL != source {
		t.Fatal("failed or canceled preview changed source authority")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		for _, loc := range []string{refused, canceled, "https://publisher.example" + refused, "https://publisher.example" + canceled} {
			var present bool
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, id, loc).Scan(&present); e != nil {
				return e
			}
			if !present {
				t.Fatal("prospective redirect evidence lost after restart")
			}
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// The full authentication middleware must admit only the read-only paging
// vocabulary. A second page never contacts the publisher or changes authority.
func TestReconciliationPagingAndQueryScope(t *testing.T) {
	ctx := t.Context()
	var old strings.Builder
	old.WriteString(`<rss><channel><title>Archive</title>`)
	for i := 0; i < 55; i++ {
		fmt.Fprintf(&old, `<item><guid>original-%d</guid><title>Recording %d</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio/%d.mp3" length="1000" type="audio/mpeg"/></item>`, i, i, i)
	}
	old.WriteString(`</channel></rss>`)
	app, id := nativeManagementApp(t, old.String())
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	calls := 0
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		return syntheticResponse(req, []byte(strings.ReplaceAll(old.String(), "<guid>original-", "<guid>replacement-")), "application/rss+xml"), nil
	})
	base := "/podcasts/" + publicID(id)
	w := request(h, postRequest(base+"/reconciliation", session, currentPauseForm(t, app.Roots.catalogue, id, nil)))
	if w.Code != 303 {
		t.Fatal("preview", w.Code)
	}
	path := w.Header().Get("Location")
	get := func(suffix string) *httptest.ResponseRecorder {
		r := protectedRequest("GET", path+suffix, nil)
		r.AddCookie(session.cookie)
		return request(h, r)
	}
	for _, tc := range []struct {
		query string
		rows  int
	}{{"", 50}, {"?page=1", 5}, {"?page=0", 50}} {
		w = get(tc.query)
		if w.Code != 200 || strings.Count(w.Body.String(), "<td>Same audio address and matching details</td>") != tc.rows {
			t.Fatal("wrong bounded page", tc.query, w.Code)
		}
	}
	for _, q := range []string{"?page=2", "?page=-1", "?page=01", "?page=", "?page=0&page=1", "?page=0&unknown=x", "?unknown=x", "?page=%zz"} {
		if w = get(q); w.Code != 400 {
			t.Fatal("invalid query accepted", q, w.Code)
		}
	}
	if w = request(h, postRequest(path+"?page=1", session, url.Values{"action": {"apply"}, "confirm": {"yes"}})); w.Code != 400 {
		t.Fatal("write with paging query accepted", w.Code)
	}
	if calls != 1 {
		t.Fatal("pagination or invalid request contacted publisher", calls)
	}
	catalogueCount(t, app.Roots.catalogue, "publisher_identity_links", 0)
	catMust(t, app.Roots.catalogue.fullIntegrity(ctx))
}
