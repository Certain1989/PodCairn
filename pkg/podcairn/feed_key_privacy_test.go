package podcairn

import (
	"database/sql"
	"net/http"
	"testing"
)

// The subscription's own address may carry its access key under any name and
// in readable words. It stays private wherever the publisher repeats it, also
// after a redirect or once the subscription has moved to another address.
func TestReadableFeedKeyStaysPrivate(t *testing.T) {
	const key = "violet-orchard-lantern"
	const plain, private = "https://feeds.example/rss", "https://feeds.example/rss?access=" + key
	check := func(t *testing.T, meta *PodcastMeta, want bool) {
		t.Helper()
		if !meta.metadataClassified {
			t.Fatal("feed not classified")
		}
		if got := podcastLabel(meta) != meta.Title; got != want {
			t.Errorf("title withheld %t, want %t", got, want)
		}
		_, e := publisherNoteHTMLScoped(&passthroughMetadata{ctx: t.Context(), meta: meta}, []byte("Listen with "+key+" today"), plain, true)
		if got := e != nil; got != want {
			t.Errorf("notes withheld %t, want %t", got, want)
		}
		if got := !(&passthroughMetadata{ctx: t.Context(), meta: meta}).ownerOpaque([]byte("key " + key)); got != want {
			t.Errorf("tag withheld %t, want %t", got, want)
		}
	}
	document := func(media string) []byte {
		return []byte(`<rss><channel><title>Show Violet-Orchard-Lantern</title><item><guid>one</guid><title>One</title><enclosure url="` + media + `" type="audio/mpeg"/></item></channel></rss>`)
	}
	ordinary := document("https://media.example/1.mp3?show=" + key)
	for _, v := range []struct {
		name, requested, effective string
		withheld                   bool
	}{
		{"requested", private, private, true},
		{"redirected", plain, private, true},
		{"left by redirect", private, plain, true},
		{"fragment", plain + "#" + key, plain, true},
		{"media only", plain, plain, false},
	} {
		t.Run(v.name, func(t *testing.T) {
			feed, e := parseFeedScoped(ordinary, nil, v.effective)
			catMust(t, e)
			meta := &PodcastMeta{Title: feed.Channel.Title, FeedURL: v.requested, descriptiveMetadata: true}
			classifyFeedPrivacy(meta, collectFeedPrivacy(feed, v.requested, v.effective))
			check(t, meta, v.withheld)
		})
	}

	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	hop := false
	client := &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
		if hop && req.URL.RawQuery == "" {
			res := syntheticResponse(req, nil, "text/plain")
			res.StatusCode = http.StatusFound
			res.Header.Set("Location", private)
			return res, nil
		}
		return syntheticResponse(req, ordinary, "application/rss+xml"), nil
	})}}
	stored := func(id string) *PodcastMeta {
		var m PodcastMeta
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) (e error) {
			if m, e = catalogueMeta(ctx, q, id); e != nil {
				return e
			}
			return classifyCatalogue(ctx, q, id, &m)
		}))
		return &m
	}
	id, e := createCatalogueSubscription(ctx, r, client, plain)
	catMust(t, e)
	check(t, stored(id), false)
	hop = true
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(t, stored(id), true)

	moved, e := createCatalogueSubscription(ctx, r, client, private)
	catMust(t, e)
	check(t, stored(moved), true)
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, moved, "https://feeds.example/other"))
	check(t, stored(moved), true)
}
