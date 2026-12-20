package podcairn

import (
	"database/sql"
	"net/http"
	"slices"
	"testing"
)

// Real show notes often contain doubly escaped query separators, which leave
// a literal ';' in the link. Such a link must not abandon classification of
// the whole podcast, and values after either separator stay protected.
func TestFeedPrivacySemicolonQueryKeepsTitles(t *testing.T) {
	const base = "https://publisher.example/show/feed.xml"
	const feed = `<rss><channel><title>Synthetic History Hour</title>` +
		`<description><![CDATA[<a href="https://shop.example/checkout?plan%5Bid%5D=10&amp;amp;price%5Bid%5D=20">Support</a> ` +
		`<a href="https://cdn.example/clip?x=1;token=privatevalue987">Clip</a>]]></description>` +
		`<item><guid>synthetic-guid-1</guid><title>1. The First Collapse</title><enclosure url="https://media.example/one.mp3" length="10" type="audio/mpeg"/></item>` +
		`<item><guid>synthetic-guid-2</guid><title>2. Leaked privatevalue987 title</title><enclosure url="https://media.example/two.mp3" length="10" type="audio/mpeg"/></item>` +
		`</channel></rss>`
	r, _, _ := syntheticArchiveWithProfile(t, "private")
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != base {
			t.Fatal("unexpected acquisition request")
		}
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	ctx := t.Context()
	id, e := createCatalogueSubscription(ctx, r, client, base)
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if folder != "synthetic-history-hour" {
		t.Fatalf("folder = %q, want publisher title slug", folder)
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		m, e := catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, q, id, &m); e != nil {
			return e
		}
		if !m.metadataClassified || podcastLabel(&m) != "Synthetic History Hour" {
			t.Fatalf("podcast label = %q, classified %v", podcastLabel(&m), m.metadataClassified)
		}
		for title, want := range map[string]string{
			"1. The First Collapse":           "1. The First Collapse",
			"2. Leaked privatevalue987 title": "Episode",
		} {
			ep := EpisodeEntry{Title: title}
			if got := episodeLabel(&m, &ep); got != want {
				t.Fatalf("episode label for %q = %q, want %q", title, got, want)
			}
		}
		return nil
	}))
}

func TestVisitQueryValuesProtectsSuperset(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"a=1&amp;b=2", []string{"1", "2", "", "2"}},
		{"x=1;token=secret", []string{"1;token=secret", "1", "secret"}},
		{"ok=v%20w", []string{"v w"}},
		{"", nil},
	} {
		var got []string
		if !visitQueryValues(tc.raw, func(_, v string) bool { got = append(got, v); return true }) {
			t.Fatalf("%q: visit stopped", tc.raw)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%q: values %q, want %q", tc.raw, got, tc.want)
		}
	}
	for _, bad := range []string{"bad=%zz&ok=v", "%zz=v", "a=1;b=%zz"} {
		if visitQueryValues(bad, func(string, string) bool { return true }) {
			t.Fatalf("%q: malformed escape accepted", bad)
		}
	}
	calls := 0
	if visitQueryValues("a=1&b=2", func(string, string) bool { calls++; return false }) || calls != 1 {
		t.Fatal("refused value did not stop traversal")
	}
}
