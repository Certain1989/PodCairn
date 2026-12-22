package podcairn

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const previewFixture = `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>
<title><![CDATA[Synthetic Ages & Empires]]></title>
<itunes:author>Synthetic Narrator</itunes:author>
<itunes:image href="https://publisher.example/cover.jpg"/>
<description><![CDATA[<p>A <b>synthetic</b> history show. Support it at https://support.example/join?a=1&amp;b=2 today.</p>]]></description>
<item><guid>g1</guid><title>First Dynasty</title><pubDate>Mon, 03 Jan 2022 10:00:00 GMT</pubDate><enclosure url="https://publisher.example/1.mp3" type="audio/mpeg" length="1"/></item>
<item><guid>g3</guid><title>Third Dynasty</title><pubDate>Sat, 05 Oct 2024 10:00:00 GMT</pubDate><enclosure url="https://publisher.example/3.mp3" type="audio/mpeg" length="1"/></item>
<item><guid>g2</guid><title>Second Dynasty</title><pubDate>Wed, 01 Mar 2023 10:00:00 GMT</pubDate><enclosure url="https://publisher.example/2.mp3" type="audio/mpeg" length="1"/></item>
<item><guid>g4</guid><title>Undated Bonus</title><enclosure url="https://publisher.example/4.mp3" type="audio/mpeg" length="1"/></item>
<item><guid>g5</guid><title>Fourth Dynasty</title><pubDate>Sun, 01 Dec 2024 10:00:00 GMT</pubDate><enclosure url="https://publisher.example/5.mp3" type="audio/mpeg" length="1"/></item>
</channel></rss>`

// A directly entered public feed gets the same checked preview and
// confirmation step as a directory selection, without an enabled directory.
func TestDirectRSSPreviewConfirmation(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	other := sessionFor(t, g)
	app.directory = nil
	const source = "https://publisher.example/preview-feed"
	calls := 0
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != source {
			t.Fatalf("preview fetched %q", req.URL.Redacted())
		}
		return syntheticResponse(req, []byte(previewFixture), "application/rss+xml"), nil
	})
	w := request(h, protectedRequest("GET", "/add", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `formaction="/add/rss-preview"`) {
		t.Fatal("direct preview not offered")
	}
	for _, tc := range []struct {
		name string
		form url.Values
		code int
	}{
		{"credential", url.Values{"url": {"https://publisher.example/feed?token=synthetic-secret"}}, 422},
		{"path-credential", url.Values{"url": {"https://publisher.example/token=synthetic-secret/feed"}}, 422},
		{"plain-http-port", url.Values{"url": {"http://publisher.example:8080/feed"}}, 400},
		{"bad-strict", url.Values{"url": {source}, "strict_metadata": {"no"}}, 400},
		{"extra-field", url.Values{"url": {source}, "choice": {"x"}}, 400},
	} {
		if w = request(h, postRequest("/add/rss-preview", s, tc.form)); w.Code != tc.code || strings.Contains(w.Body.String(), "synthetic-secret") {
			t.Fatalf("%s: status %d", tc.name, w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("refused preview fetched a feed")
	}
	w = request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}}))
	body := w.Body.String()
	if w.Code != 200 || calls != 1 {
		t.Fatalf("preview status %d calls %d", w.Code, calls)
	}
	for _, want := range []string{
		"Synthetic Ages &amp; Empires", "Synthetic Narrator", "A synthetic history show. Support it at today.",
		"<dd>5 (4 dated)</dd>", "3 Jan 2022 to 1 Dec 2024", "Yes, downloaded and checked after you subscribe",
		"1 Dec 2024</time> — Fourth Dynasty", "5 Oct 2024</time> — Third Dynasty", "1 Mar 2023</time> — Second Dynasty",
		"Nothing is subscribed or archived yet",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("preview lacks %q", want)
		}
	}
	for _, bad := range []string{"First Dynasty", "Undated Bonus", "cover.jpg", "support.example", "<b>synthetic", `src="https:`, source} {
		if strings.Contains(body, bad) {
			t.Fatalf("preview contains %q", bad)
		}
	}
	token := managementHidden(t, body, "choice")
	confirm := url.Values{"choice": {token}, "confirm": {"yes"}}
	if w = request(h, postRequest("/add/confirm", other, confirm)); w.Code != 409 {
		t.Fatal("cross-session confirmation admitted")
	}
	if w = request(h, postRequest("/add/confirm", s, confirm)); w.Code != 202 || len(app.scheduler.queue) != 1 {
		t.Fatalf("confirmation not queued: %d", w.Code)
	}
	if job := app.scheduler.queue[0]; job.kind != "add" || job.locator != source || job.strictMetadata {
		t.Fatal("confirmation did not reuse the direct add job")
	}
	if w = request(h, postRequest("/add/confirm", s, confirm)); w.Code != 409 {
		t.Fatal("replayed confirmation admitted")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
	app.scheduler.runJob(app.scheduler.queue[0])
	catalogueCount(t, app.Roots.catalogue, "podcasts", 2)
	if w = request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}})); w.Code != 409 || !strings.Contains(w.Body.String(), "already subscribed") {
		t.Fatalf("existing subscription previewed: %d", w.Code)
	}
}

func TestDirectRSSPreviewKeepsConservativeRedaction(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	const source = "https://publisher.example/strict-feed"
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(previewFixture), "application/rss+xml"), nil
	})
	w := request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}, "strict_metadata": {"yes"}}))
	if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic history show") || !strings.Contains(w.Body.String(), "You chose careful names") {
		t.Fatalf("strict preview status %d", w.Code)
	}
	w = request(h, postRequest("/add/confirm", s, url.Values{"choice": {managementHidden(t, w.Body.String(), "choice")}, "confirm": {"yes"}}))
	if w.Code != 202 || len(app.scheduler.queue) != 1 || !app.scheduler.queue[0].strictMetadata {
		t.Fatalf("strict selection lost: %d", w.Code)
	}
}

func TestPreviewPlainText(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"<p>One &amp; two</p><p>three</p>", "One & two three"},
		{"Visit www.example.test or https://x.example/a now", "Visit or now"},
		{"a\u200bb\tc", "a b c"},
		{strings.Repeat("word ", 100), strings.TrimSpace(strings.Repeat("word ", 56)) + "…"},
	} {
		if got := previewPlainText(tc.in, previewDescriptionRunes); got != tc.want {
			t.Fatalf("%q: got %q", tc.in, got)
		}
	}
}
