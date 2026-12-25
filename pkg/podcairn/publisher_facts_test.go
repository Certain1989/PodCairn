package podcairn

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
)

func storedFacts(t *testing.T, c *catalogue) map[string]itemFacts {
	t.Helper()
	found := map[string]itemFacts{}
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT coalesce(e.guid,'no-guid'),coalesce(f.enclosure_type,''),coalesce(f.guid_permalink,'') FROM episodes e JOIN publisher_item_facts f ON f.episode_id=e.episode_id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var guid string
			var v itemFacts
			if e = rows.Scan(&guid, &v.enclosureType, &v.permalink); e != nil {
				return e
			}
			found[guid] = v
		}
		return rows.Err()
	}))
	return found
}

// What an item declares is kept per episode. It follows the feed, stays when
// the episode leaves it, and archives of earlier versions are filled up.
func TestPublisherItemFacts(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	item := func(guid, attribute, name, kind string) string {
		if guid != "" {
			guid = `<guid` + attribute + `>` + guid + `</guid>`
		}
		return `<item>` + guid + `<title>` + name + `</title><pubDate>Thu, 01 Jan 2026 12:00:00 GMT</pubDate><enclosure url="https://media.invalid/` + name + `.mp3"` + kind + `/></item>`
	}
	items := []string{
		item("one", ` isPermaLink="false"`, "one", ` type="audio/mpeg"`),
		item("two", ` isPermaLink=" TRUE "`, "two", ` type="audio/x-m4a; codecs=x"`),
		item("three", ``, "three", ``),
		item("", ``, "four", ` type="audio/flac"`),
	}
	conditional := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != "" {
			conditional++
			w := syntheticResponse(req, nil, "")
			w.StatusCode = http.StatusNotModified
			return w, nil
		}
		w := syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title>`+strings.Join(items, "")+`</channel></rss>`), "application/rss+xml")
		w.Header.Set("ETag", `"synthetic"`)
		return w, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	check := func(want map[string]itemFacts) {
		t.Helper()
		got := storedFacts(t, c)
		if len(got) != len(want) {
			t.Fatalf("facts %+v", got)
		}
		for guid, v := range want {
			if got[guid] != v {
				t.Fatalf("%s: %+v, want %+v", guid, got[guid], v)
			}
		}
	}
	want := map[string]itemFacts{"one": {"audio/mpeg", "false"}, "two": {"audio/x-m4a; codecs=x", "true"}, "three": {"", permalinkAbsent}, "no-guid": {"audio/flac", permalinkAbsent}}
	check(want)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	if conditional != 1 {
		t.Fatal("complete facts must not cost a full read", conditional)
	}

	// As after the upgrade: the publisher no longer answers, but the stored
	// feed still has the declared types.
	upgraded := func() {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM publisher_item_facts`); return e }))
		c.factsRead.Clear()
	}
	upgraded()
	gone := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		w := syntheticResponse(req, nil, "")
		w.StatusCode = http.StatusForbidden
		return w, nil
	})
	if e = refreshCatalogue(ctx, r, gone, id, nil); e == nil {
		t.Fatal("refusal not reported")
	}
	check(map[string]itemFacts{"one": {"audio/mpeg", ""}, "two": {"audio/x-m4a; codecs=x", ""}, "three": {}, "no-guid": {"audio/flac", ""}})
	// The first answer after that is read in full, once.
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(want)
	if conditional != 1 {
		t.Fatal("facts left open by a conditional request")
	}
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	if conditional != 2 {
		t.Fatal("feed read in full again")
	}

	// A changed declaration replaces the old one, a withdrawn episode keeps it.
	items = []string{item("one", ``, "one", ` type="audio/ogg"`), items[2], items[3]}
	upgradedClient := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		req.Header.Del("If-None-Match")
		return client.Do(req)
	})
	catMust(t, refreshCatalogue(ctx, r, upgradedClient, id, nil))
	want["one"] = itemFacts{"audio/ogg", permalinkAbsent}
	check(want)
	catMust(t, c.fullIntegrity(ctx))

	for _, kind := range []string{strings.Repeat("a", maxEnclosureType+1), "audio/\xff", "audio/\x00"} {
		if got := declaredFacts(RSSItem{Enclosure: RSSEnclosure{Type: kind}}); got.enclosureType != "" {
			t.Fatalf("type %q accepted", kind)
		}
	}
}
