package podcairn

import (
	"database/sql"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestRSSPublisherNoteRolesAndFormatting(t *testing.T) {
	ctx := t.Context()
	rich := `<p>Publisher <strong>formatted</strong> notes and <a href="https://public.example/article">a reference</a>.</p><ul><li>First point</li><li>Second point</li></ul><script>hidden secret</script><span hidden>Hidden marker A<b>Hidden child</b></span><div style="display:none">Hidden marker B</div><x:span xmlns:x="urn:synthetic">Hidden marker C</x:span><img src="https://tracking.example/pixel"/><a href="https://public.example/account?token=secret">unsafe link</a>`
	r, _ := companionPendingFixture(t, `<description>Same publisher text</description><itunes:summary xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd">Same publisher text</itunes:summary><content:encoded xmlns:content="http://purl.org/rss/1.0/modules/content/"><![CDATA[`+rich+`]]></content:encoded>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	catalogueCount(t, r.catalogue, "companion_assets", 4) // three notes and the picture still to fetch
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var body string
		e := q.QueryRowContext(ctx, "SELECT asset_id,body FROM companion_assets WHERE locator LIKE 'inline:notes:encoded:%'").Scan(&id, &body)
		if e == nil && body != rich {
			t.Fatal("publisher original changed")
		}
		return e
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	doc := g.feed(t, testPodcastID, cred, 1)
	item := doc.Channel.Items[0]
	if item.Description != "Same publisher text" || item.Summary != "Same publisher text" {
		t.Fatalf("role identity lost: %q, %q", item.Description, item.Summary)
	}
	for _, want := range []string{"<strong>formatted</strong>", `<a href="https://public.example/article">a reference</a>`, "<li>First point</li>"} {
		if !strings.Contains(item.Encoded, want) {
			t.Fatalf("safe formatting missing: %q", item.Encoded)
		}
	}
	for _, bad := range []string{"hidden secret", "Hidden marker", "Hidden child", "tracking.example", "token=secret", "<script", "<img"} {
		if strings.Contains(item.Encoded, bad) {
			t.Fatal("unsafe output")
		}
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(strings.Repeat("x", len(rich))), id)
		return e
	}))
	item = g.feed(t, testPodcastID, cred, 1).Channel.Items[0]
	if item.Encoded != "" || item.Description != "Same publisher text" || item.Summary != "Same publisher text" {
		t.Fatal("role scoped corruption not isolated")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(rich), id)
		return e
	}))
	if g.feed(t, testPodcastID, cred, 1).Channel.Items[0].Encoded == "" {
		t.Fatal("restored role missing")
	}
}

// A note that repeats a private feed value stays out of the feed, and the log
// says so once without quoting it.
func TestRSSWithheldNoteDiagnostic(t *testing.T) {
	ctx := t.Context()
	const secret = "Zk4vT9qLm2Xw8RbN5cYh"
	r, _ := companionPendingFixture(t, `<description>Listen with `+secret+`</description><podcast:transcript url="https://example.invalid/t.txt?token=`+secret+`" type="text/plain"/>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	out := captureLog(t)
	for range 2 {
		if v := g.feed(t, testPodcastID, cred, 1).Channel.Items[0].Description; v != "" {
			t.Fatalf("private note delivered: %q", v)
		}
	}
	bad := cred
	bad.secret = strings.Repeat("A", 43)
	for range 2 {
		if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", bad, nil, nil); code != 401 {
			t.Fatalf("status %d", code)
		}
	}
	log := out.String()
	if strings.Count(log, "item left out of the private feed") != 1 || !strings.Contains(log, `item="show notes"`) || strings.Count(log, "private feed access denied") != 1 {
		t.Fatalf("diagnostics: %s", log)
	}
	if strings.Contains(log, secret) || strings.Contains(log, bad.secret) || strings.Contains(log, cred.user) {
		t.Fatal("log discloses a private value")
	}
}

func TestWithheldTitleDiagnostic(t *testing.T) {
	meta := &PodcastMeta{Title: "https://example.invalid/private", metadataClassified: true, descriptiveMetadata: true}
	if !titleWithheld(meta) {
		t.Fatal("replaced title not recognized")
	}
	meta.Title = " Ordinary title "
	if titleWithheld(meta) {
		t.Fatal("ordinary title reported")
	}
	meta.Title = ""
	if titleWithheld(meta) {
		t.Fatal("absent title reported")
	}
}
