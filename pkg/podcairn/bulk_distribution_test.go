package podcairn

import (
	"database/sql"
	"fmt"
	"html"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestBulkPrivateFeedsAndApproval(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	c := r.catalogue
	labelFixtureArchives(t, c, 3, 70)
	id := func(n int) string { return fmt.Sprintf("%032x", n) }
	full := id(70)
	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) { app, a.scheduler = a, newScheduler(ctx, a) })
	count := func(query string, args ...any) (n int) {
		t.Helper()
		catMust(t, c.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, query, args...).Scan(&n) }))
		return n
	}
	state := func() bulkState { t.Helper(); v, e := app.bulk.read(g.csrf); catMust(t, e); return v }
	post := func(op string, form url.Values, want int) string {
		t.Helper()
		if form == nil {
			form = url.Values{}
		}
		form.Set("operation", op)
		form.Set("revision", state().Revision)
		code, header, b := g.exchange(t, "POST", "/bulk", rssTestCredential{}, nil, form)
		if code != want {
			t.Fatalf("bulk %s status %d want %d", op, code, want)
		}
		if want == 200 && header.Get("Cache-Control") != "no-store" {
			t.Fatal("credentials may be cached")
		}
		return html.UnescapeString(string(b))
	}
	targets := func(ids ...string) url.Values {
		v := url.Values{}
		for _, id := range ids {
			v.Add("target", testBulkTarget(t, c, id).encoded())
		}
		return v
	}

	// Distribution must be on; a preview neither publishes nor creates.
	post("add", targets(id(66), id(67), full), 303)
	post("preview", url.Values{"action": {"publish"}, "credential_type": {"basic"}, "username": {"sam"}, "client": {"Phone"}}, 303)
	if v := state(); !strings.Contains(v.Results[0].Outcome, "private RSS is off") {
		t.Fatal("disabled distribution not explained", v.Results)
	}
	g.action(t, "/settings/distribution", "enable", "", 303)
	for range 8 {
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := issueRSSGrant(ctx, tx, app.rss.origin, full, "", rssBasic, "")
			return e
		}))
	}
	for _, bad := range []url.Values{
		{"action": {"publish"}, "credential_type": {"none"}},
		{"action": {"publish"}, "credential_type": {"basic"}, "username": {"not a name"}},
		{"action": {"publish"}, "credential_type": {"basic"}, "client": {"https://example.invalid/?token=x"}},
	} {
		post("preview", bad, 400)
	}
	post("preview", url.Values{"action": {"publish"}, "credential_type": {"basic"}, "username": {"sam"}, "client": {"Phone"}}, 303)
	if v := state(); v.Results[0].Outcome != "Eligible" || !strings.Contains(v.Results[2].Outcome, "eight credentials") || count(`SELECT count(*) FROM rss_podcasts`) != 0 {
		t.Fatal("publication preview", v.Results)
	}
	revision := state().Revision
	page := post("apply", nil, 200)
	passwords := regexp.MustCompile(`Password: <code[^>]*>([^<]+)</code>`).FindAllStringSubmatch(page, -1)
	if len(passwords) != 2 || passwords[0][1] == passwords[1][1] || strings.Count(page, "Username: <code>sam</code>") != 2 {
		t.Fatal("one-time credentials", len(passwords))
	}
	if count(`SELECT count(*) FROM rss_podcasts`) != 2 || count(`SELECT count(*) FROM rss_grants WHERE client_label='Phone' AND login_name='sam'`) != 2 {
		t.Fatal("publication not stored")
	}
	for i, n := range []int{66, 67} {
		feed := "/archive/" + id(n) + "/feed.xml"
		if code, _, _ := g.exchange(t, "GET", feed, rssTestCredential{"sam", passwords[i][1]}, nil, nil); code == 401 || code == 404 {
			t.Fatal("new credential refused", code)
		}
		if code, _, _ := g.exchange(t, "GET", feed, rssTestCredential{"sam", passwords[1-i][1]}, nil, nil); code != 401 {
			t.Fatal("credential accepted for another podcast", code)
		}
	}
	// Nothing remembered holds a secret, and the confirmation cannot repeat.
	remembered := fmt.Sprintf("%+v", state())
	for _, p := range passwords {
		if strings.Contains(remembered, p[1]) {
			t.Fatal("secret kept in the selection")
		}
	}
	if code, _, _ := g.exchange(t, "POST", "/bulk", rssTestCredential{}, nil, url.Values{"operation": {"apply"}, "revision": {revision}}); code != 409 || count(`SELECT count(*) FROM rss_grants`) != 10 {
		t.Fatal("publication repeated", code)
	}
	// A taken user name fails that podcast alone; a private URL needs none.
	post("add", targets(id(66), id(68)), 303)
	post("preview", url.Values{"action": {"publish"}, "credential_type": {"basic"}, "username": {"sam"}}, 303)
	post("apply", nil, 200)
	if v := state(); !strings.Contains(v.Results[0].Outcome, "already used") || v.Results[1].Outcome != "Published" {
		t.Fatal("taken user name", v.Results)
	}
	post("add", targets(id(69)), 303)
	post("preview", url.Values{"action": {"publish"}, "credential_type": {"url"}, "username": {"sam"}}, 303)
	page = post("apply", nil, 200)
	if !strings.Contains(page, "Private address: <code") || !strings.Contains(page, "/archive/"+id(69)+"/url/") || strings.Contains(page, "Password: <code") {
		t.Fatal("private URL publication")
	}

	// A subscription that changed after the preview is not published.
	late := testBulkTarget(t, c, id(66))
	late.Generation--
	if _, got := app.bulkPublish(ctx, late, bulkCredential{Kind: rssBasic, Login: "late"}); got == "Published" || count(`SELECT count(*) FROM rss_grants WHERE login_name='late'`) != 0 {
		t.Fatal("outdated publication applied", got)
	}

	// After a move every credential waits; one confirmation approves the
	// selected podcasts and leaves the others waiting.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE rss_grants SET restore_pending=1`)
		return e
	}))
	credential := rssTestCredential{"sam", passwords[0][1]}
	feed := "/archive/" + id(66) + "/feed.xml"
	if code, _, _ := g.exchange(t, "GET", feed, credential, nil, nil); code != 401 {
		t.Fatal("unreviewed credential accepted", code)
	}
	// Nor are its credentials approved.
	outdated := testBulkTarget(t, c, id(66))
	outdated.Generation--
	if got := app.bulkApprove(ctx, outdated); count(`SELECT count(*) FROM rss_grants WHERE restore_pending=1`) != 12 {
		t.Fatal("outdated approval applied", got)
	}
	post("add", targets(id(65), id(66), full), 303)
	post("preview", url.Values{"action": {"approve"}}, 303)
	if v := state(); !strings.Contains(v.Results[0].Outcome, "no credential waits") || count(`SELECT count(*) FROM rss_grants WHERE restore_pending=1`) != 12 {
		t.Fatal("approval preview", v.Results)
	}
	post("apply", nil, 303)
	if v := state(); v.Results[1].Outcome != "1 credential approved" || v.Results[2].Outcome != "8 credentials approved" || count(`SELECT count(*) FROM rss_grants WHERE restore_pending=1`) != 3 {
		t.Fatal("approval outcomes", v.Results)
	}
	if code, _, _ := g.exchange(t, "GET", feed, credential, nil, nil); code == 401 || code == 404 {
		t.Fatal("approved credential refused", code)
	}
	// Everything the filter shows can be selected at once, up to the limit.
	post("add-all", nil, 303)
	if n := len(state().Targets); n != count(`SELECT count(*) FROM podcasts`) {
		t.Fatal("matching subscriptions", n)
	}
}
