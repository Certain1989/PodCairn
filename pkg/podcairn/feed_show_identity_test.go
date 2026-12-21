package podcairn

import (
	"database/sql"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const (
	syntheticShowGUID = "917393e3-1b1e-5cef-ace4-edaa54e1f810"
	otherShowGUID     = "a7c3b5e2-0d4f-5a6b-8c9d-0e1f2a3b4c5d"
)

func showGUIDFeed(decl string) string {
	return `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Synthetic Show</title>` + decl +
		`<item><guid>s1</guid><title>One</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/one.mp3" length="1000" type="audio/mpeg"/></item></channel></rss>`
}

func TestShowIdentityDeclaration(t *testing.T) {
	legacy := `xmlns:old="https://github.com/Podcastindex-org/podcast-namespace/blob/main/docs/1.0.md"`
	for _, tc := range []struct {
		name, decl, want string
	}{
		{"canonical", `<podcast:guid>` + syntheticShowGUID + `</podcast:guid>`, syntheticShowGUID},
		{"case and space", `<podcast:guid> ` + strings.ToUpper(syntheticShowGUID) + "\n</podcast:guid>", syntheticShowGUID},
		{"historical namespace", `<old:guid ` + legacy + `>` + syntheticShowGUID + `</old:guid>`, syntheticShowGUID},
		{"repeated equal", `<podcast:guid>` + syntheticShowGUID + `</podcast:guid><podcast:guid>` + strings.ToUpper(syntheticShowGUID) + `</podcast:guid>`, syntheticShowGUID},
		{"conflicting", `<podcast:guid>` + syntheticShowGUID + `</podcast:guid><podcast:guid>` + otherShowGUID + `</podcast:guid>`, ""},
		{"invalid then valid", `<podcast:guid>not-a-uuid</podcast:guid><podcast:guid>` + syntheticShowGUID + `</podcast:guid>`, ""},
		{"braced", `<podcast:guid>{` + syntheticShowGUID + `}</podcast:guid>`, ""},
		{"unhyphenated", `<podcast:guid>` + strings.ReplaceAll(syntheticShowGUID, "-", "") + `</podcast:guid>`, ""},
		{"attribute", `<podcast:guid kind="x">` + syntheticShowGUID + `</podcast:guid>`, ""},
		{"child element", `<podcast:guid><b>` + syntheticShowGUID + `</b></podcast:guid>`, ""},
		{"other namespace", `<x:guid xmlns:x="https://other.example/ns">` + syntheticShowGUID + `</x:guid>`, ""},
		{"none", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var feed RSSFeed
			if e := xml.Unmarshal([]byte(showGUIDFeed(tc.decl)), &feed); e != nil {
				t.Fatal(e)
			}
			if got := feed.Channel.show.guid(); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if tc.decl != "" && !strings.Contains(feed.Channel.PublisherMetadata, "guid") {
				t.Fatal("declaration not retained privately")
			}
		})
	}
	for _, tc := range []struct{ a, b, want string }{
		{syntheticShowGUID, syntheticShowGUID, "same"},
		{syntheticShowGUID, otherShowGUID, "different"},
		{"", syntheticShowGUID, "undeclared"},
		{syntheticShowGUID, "", "undeclared"},
	} {
		if got := compareShowIdentity(tc.a, tc.b); got != tc.want {
			t.Fatalf("%q %q: %s", tc.a, tc.b, got)
		}
	}
}

func showGUIDOf(t *testing.T, c *catalogue, id string) string {
	t.Helper()
	var v sql.NullString
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT show_guid FROM podcasts WHERE podcast_id=?`, id).Scan(&v)
	}))
	return v.String
}

// The accepted snapshot's show identifier is stored, offered as a
// non-blocking duplicate hint, and never delivered in archive RSS.
func TestShowIdentityStoredAndHinted(t *testing.T) {
	app, id := nativeManagementApp(t, showGUIDFeed(`<podcast:guid>`+syntheticShowGUID+`</podcast:guid>`))
	if got := showGUIDOf(t, app.Roots.catalogue, id); got != syntheticShowGUID {
		t.Fatalf("stored show identifier %q", got)
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	app.directory = nil
	feeds := map[string]string{
		"https://mirror.example/same":       showGUIDFeed(`<podcast:guid>` + strings.ToUpper(syntheticShowGUID) + `</podcast:guid>`),
		"https://mirror.example/other":      showGUIDFeed(`<podcast:guid>` + otherShowGUID + `</podcast:guid>`),
		"https://mirror.example/undeclared": showGUIDFeed(``),
	}
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		body, ok := feeds[req.URL.String()]
		if !ok {
			return nil, fmt.Errorf("synthetic unavailable")
		}
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	for source, hinted := range map[string]bool{"https://mirror.example/same": true, "https://mirror.example/other": false, "https://mirror.example/undeclared": false} {
		w := request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}}))
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "same show identifier") != hinted || hinted && !strings.Contains(body, `href="/podcasts/`+publicID(id)+`"`) {
			t.Fatalf("%s: status %d hint %v", source, w.Code, hinted)
		}
		if strings.Contains(body, syntheticShowGUID) || strings.Contains(body, otherShowGUID) {
			t.Fatalf("%s: preview shows the identifier", source)
		}
		if hinted {
			// A hint never blocks the subscription.
			w = request(h, postRequest("/add/confirm", s, url.Values{"choice": {managementHidden(t, body, "choice")}, "confirm": {"yes"}}))
			if w.Code != 202 {
				t.Fatalf("hinted subscription refused: %d", w.Code)
			}
		}
	}
}

func TestShowIdentityReconciliationIndicator(t *testing.T) {
	app, id := nativeManagementApp(t, showGUIDFeed(`<podcast:guid>`+syntheticShowGUID+`</podcast:guid>`))
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	base := "/podcasts/" + publicID(id)
	prospective := ""
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "example.invalid" {
			return nil, fmt.Errorf("synthetic unavailable")
		}
		return syntheticResponse(req, []byte(prospective), "application/rss+xml"), nil
	})
	for _, tc := range []struct{ decl, want string }{
		{`<podcast:guid>` + syntheticShowGUID + `</podcast:guid>`, "Both feeds declare the same show identifier"},
		{`<podcast:guid>` + otherShowGUID + `</podcast:guid>`, "The feeds declare different show identifiers"},
		{``, "declares no usable show identifier"},
	} {
		prospective = showGUIDFeed(tc.decl)
		w := request(h, postRequest(base+"/source", session, currentPauseForm(t, app.Roots.catalogue, id, url.Values{"url": {"https://example.invalid/new-feed"}, "mode": {"rotate"}, "confirm": {"yes"}})))
		if w.Code != 303 {
			t.Fatalf("preview %d", w.Code)
		}
		path := w.Header().Get("Location")
		r := protectedRequest("GET", path, nil)
		r.AddCookie(session.cookie)
		w = request(h, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), otherShowGUID) || strings.Contains(w.Body.String(), syntheticShowGUID) {
			t.Fatalf("indicator %q missing: %d", tc.want, w.Code)
		}
		if w = request(h, postRequest(path, session, url.Values{"action": {"cancel"}})); w.Code != 303 {
			t.Fatal("cancel", w.Code)
		}
	}
	// The current-source preview has no comparison.
	prospective = showGUIDFeed(`<podcast:guid>` + otherShowGUID + `</podcast:guid>`)
	w := request(h, postRequest(base+"/reconciliation", session, currentPauseForm(t, app.Roots.catalogue, id, nil)))
	if w.Code != 303 {
		t.Fatalf("current preview %d", w.Code)
	}
	r := protectedRequest("GET", w.Header().Get("Location"), nil)
	r.AddCookie(session.cookie)
	if w = request(h, r); w.Code != 200 || strings.Contains(w.Body.String(), "show identifier") {
		t.Fatal("current-source preview compared show identifiers")
	}
}
