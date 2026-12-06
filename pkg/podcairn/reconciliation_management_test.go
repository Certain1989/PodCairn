package podcairn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestPublisherReconciliationManagement(t *testing.T) {
	ctx := context.Background()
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
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Exact locator and consistent metadata") || strings.Contains(w.Body.String(), "replacement-synthetic-secret") || strings.Contains(w.Body.String(), "https://example.invalid/audio.mp3") {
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
	ctx := context.Background()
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
	req.Token = preview.Token
	req.Action = "reconcile-confirm"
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
	if requests != 5 {
		t.Fatal("unexpected request count", requests)
	}
}
