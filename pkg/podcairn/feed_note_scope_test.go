package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestFeedRelativeNoteScopeConsensus(t *testing.T) {
	const body = `<![CDATA[<a href="article">Article</a>]]>`
	for _, tc := range []struct{ name, declarations, value, base string }{
		{"effective", `<description>` + body + `</description>`, `<a href="article">Article</a>`, "https://publisher.example/show/feed.xml"},
		{"inherited", `<description xml:base="../notes/">` + body + `</description>`, `<a href="article">Article</a>`, "https://publisher.example/notes/"},
		{"duplicate", `<description xml:base="../notes/">` + body + `</description><description xml:base="https://publisher.example/notes/">` + body + `</description>`, `<a href="article">Article</a>`, "https://publisher.example/notes/"},
		{"conflict", `<description xml:base="../notes/">` + body + `</description><description xml:base="../other/">` + body + `</description>`, "", ""},
		{"reverse-conflict", `<description xml:base="../other/">` + body + `</description><description xml:base="../notes/">` + body + `</description>`, "", ""},
		{"invalid-base", `<description xml:base="https://publisher.example/%zz/">` + body + `</description>`, `<a href="article">Article</a>`, ""},
		{"absolute-only", `<description xml:base="../notes/"><![CDATA[<a href="https://public.example/article">Article</a>]]></description>`, `<a href="https://public.example/article">Article</a>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := parseFeedScoped([]byte(`<rss><channel><item><guid>recording</guid><enclosure url="https://media.example/audio.mp3"/>`+tc.declarations+`</item></channel></rss>`), nil, "https://publisher.example/show/feed.xml")
			catMust(t, e)
			item := f.Channel.Items[0]
			if item.Description != tc.value || item.NoteBases.Description != tc.base {
				t.Fatal("wrong note scope or conflict authority")
			}
		})
	}
}

func TestFeedRelativeNoteScopeArchive(t *testing.T) {
	ctx := context.Background()
	r, config, mediaRoot := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const source = "https://publisher.example/series.xml"
	const media = "https://media.example/audio.mp3"
	const firstBase = "https://public.example/notes/"
	const secondBase = "https://public.example/revised/"
	const note = `<p>Ordinary notes <a href="article">Reference</a>.</p><div xml:base="../other/"><a href="details">Details</a></div><base href="https://wrong.example/"/><a href="after">After</a><a href="unsafe?token=sample-marker">Unsafe</a><a href="first" href="second">Ambiguous</a><img src="pixel.png"/>`
	body := func(base string) string {
		return `<rss xmlns:c="http://purl.org/rss/1.0/modules/content/"><channel><title>Series</title><item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="` + media + `"/><c:encoded xml:base="` + base + `"><![CDATA[` + note + `]]></c:encoded></item></channel></rss>`
	}
	current := body(firstBase)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case source:
			return syntheticResponse(req, []byte(current), "application/rss+xml"), nil
		case media:
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("note link or base fetched")
			return nil, nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var original, effective, locator, digest string
		if e := q.QueryRowContext(ctx, `SELECT asset_id,body,effective,locator,sha256 FROM companion_assets WHERE episode_id=? AND locator LIKE 'inline:notes:encoded:%'`, j.id).Scan(&asset, &original, &effective, &locator, &digest); e != nil {
			return e
		}
		if original != note || effective != firstBase || digest != catalogueDigest([]byte(note)) || !validNoteScope(locator, effective, digest) {
			t.Fatal("raw notes or scoped identity lost")
		}
		return nil
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	check := func(g *rssTestGateway, base string) {
		t.Helper()
		item := g.feed(t, id, cred, 1).Channel.Items[0]
		for _, want := range []string{`href="` + base + `article"`, `href="https://public.example/other/details"`, `href="` + base + `after"`, "Ordinary notes"} {
			if !strings.Contains(item.Encoded, want) {
				t.Fatalf("qualified scoped note missing %s: %s", want, item.Encoded)
			}
		}
		for _, bad := range []string{"sample-marker", "wrong.example", "pixel.png", `href="` + base + `first"`, `href="` + base + `second"`} {
			if strings.Contains(item.Encoded, bad) {
				t.Fatal("unqualified note reference exposed")
			}
		}
	}
	check(g, firstBase)
	// The cached qualification must not survive an inconsistent scope edit.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET effective=? WHERE asset_id=?`, secondBase, asset)
		return e
	}))
	if g.feed(t, id, cred, 1).Channel.Items[0].Encoded != "" {
		t.Fatal("cached note ignored scope integrity")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET effective=? WHERE asset_id=?`, firstBase, asset)
		return e
	}))
	check(g, firstBase)
	current = body(secondBase)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(g, secondBase)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var count int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE episode_id=? AND locator LIKE 'inline:notes:encoded:%' AND sha256=?`, j.id, catalogueDigest([]byte(note))).Scan(&count); e != nil {
			return e
		}
		if count != 2 {
			t.Fatal("same bytes at different bases lost scope history")
		}
		return nil
	}))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, mediaRoot, false)
	catMust(t, e)
	defer r.Close()
	// Verify the durable scope directly after reopen without minting new grants.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var count int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE episode_id=? AND effective IN (?,?) AND sha256=?`, j.id, firstBase, secondBase, catalogueDigest([]byte(note))).Scan(&count); e != nil {
			return e
		}
		if count != 2 {
			t.Fatal("scope history lost on restart")
		}
		return nil
	}))
}
