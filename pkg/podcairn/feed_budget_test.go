package podcairn

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcceptedFeedDigestCompatibility(t *testing.T) {
	for _, feed := range []*RSSFeed{
		{}, {Channel: RSSChannel{Items: []RSSItem{}}},
		{Channel: RSSChannel{Title: "<title>", Description: "notes & \"quotes\"", MediaImage: "https://example.invalid/cover", Items: []RSSItem{{GUID: "identifier", Title: "Recording", Description: "notes"}}, ContentEncoded: "<p>notes</p>", NoteBases: publisherNoteBases{Description: "https://example.invalid/"}}, privateRefs: &feedReferenceEvidence{refs: map[string]feedReferenceKind{"https://example.invalid/": feedLocator}, incomplete: true}},
	} {
		ch := feed.Channel
		old := struct {
			Title, Author, Description, Image, ITunesImage   string
			MediaImage                                       string `json:",omitempty"`
			Items                                            []RSSItem
			ContentEncoded, ITunesSummary, PublisherMetadata string             `json:",omitempty"`
			ReferenceDigest                                  string             `json:",omitempty"`
			NoteBases                                        publisherNoteBases `json:",omitzero"`
		}{ch.Title, ch.Author(), ch.Description, ch.Image.URL, ch.ITunesImage, ch.MediaImage, ch.Items, ch.ContentEncoded, ch.ITunesSummary, ch.PublisherMetadata, feed.privateRefs.digest(), ch.NoteBases}
		raw, e := json.Marshal(old)
		catMust(t, e)
		got, e := acceptedFeedDigest(feed, len(raw))
		catMust(t, e)
		if got != catalogueDigest(raw) {
			t.Fatal("accepted representation digest changed")
		}
		if _, e = acceptedFeedDigest(feed, len(raw)-1); !errors.Is(e, errFeedCapacity) {
			t.Fatal("aggregate capacity not enforced", e)
		}
	}
}

func TestFeedBudgetAtomicAdmission(t *testing.T) {
	testFeedBudgetAtomicAdmission(t, 12000, strings.Repeat("Detailed discussion of a synthetic recording and its historical setting. ", 9))
}

func TestFeedBudgetRich100000(t *testing.T) {
	if os.Getenv("PODCAIRN_RECONCILIATION_HISTORY_STRESS") != "1" {
		t.Skip("opt-in rich publisher feed capacity stress")
	}
	testFeedBudgetAtomicAdmission(t, 100000, strings.Repeat("Discussion of a synthetic recording and its historical setting. ", 3))
}

func testFeedBudgetAtomicAdmission(t *testing.T, n int, note string) {
	t.Helper()
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	var b strings.Builder
	b.WriteString(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Synthetic rich archive</title><description>Archive notes</description>`)
	for i := range n {
		fmt.Fprintf(&b, `<item><guid>recording-%06d</guid><title>Recording %06d</title><description>%s</description><pubDate>Mon, 01 Jan 2024 12:00:00 GMT</pubDate><itunes:duration>00:05:00</itunes:duration><enclosure url="https://example.invalid/media/%06d.mp3" type="audio/mpeg" length="4096"/><podcast:transcript url="https://example.invalid/transcript/%06d.txt" type="text/plain"/></item>`, i, i, note, i, i)
	}
	b.WriteString(`</channel></rss>`)
	raw := []byte(b.String())
	if len(raw) <= maxFeedSize || len(raw) > defaultResourceBudgets().FeedBytes {
		t.Fatalf("rich fixture size %d not representative", len(raw))
	}
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, e := z.Write(raw)
	catMust(t, e)
	catMust(t, z.Close())
	b.Reset()
	body := []byte(`<rss><channel><title>Synthetic rich archive</title><item><guid>recording-000000</guid><title>Recording 000000</title><pubDate>Mon, 01 Jan 2024 12:00:00 GMT</pubDate><enclosure url="https://example.invalid/media/000000.mp3" type="audio/mpeg" length="4096"/></item></channel></rss>`)
	var compressedResponse atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		if compressedResponse.Load() {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed.Bytes())
		} else {
			_, _ = w.Write(body)
		}
	}))
	defer srv.Close()
	client := fixtureCheckedClient(ctx, srv)
	client.budgets = defaultResourceBudgets()
	client.feedSlots = make(chan struct{}, 1)
	id, e := createCatalogueSubscription(ctx, r, client, checkedFeedFixtureURL)
	catMust(t, e)
	original, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	compressedResponse.Store(true)
	client.budgets.FeedBytes = maxFeedSize
	client.budgets.FeedItems = maxFeedItems
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errBodyLimit) || !errors.Is(e, errFeedCapacity) {
		t.Fatal("low byte budget accepted or misclassified", e)
	}
	client.budgets.FeedBytes = 64 << 20
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatal("low item budget accepted", e)
	}
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if original.Generation != after.Generation {
		t.Fatal("refused input changed accepted generation")
	}
	catalogueCount(t, r.catalogue, "accepted_items", 1)
	client.budgets.FeedItems = n
	start := time.Now()
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	t.Logf("accepted %d rich items, %d XML bytes, gzip %d bytes in %s", n, len(raw), compressed.Len(), time.Since(start))
	catalogueCount(t, r.catalogue, "accepted_items", n)
	catalogueCount(t, r.catalogue, "episodes", n)
	client.budgets, _ = resourcePreset("constrained")
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatal("constrained profile did not refuse next fetch", e)
	}
	catalogueCount(t, r.catalogue, "accepted_items", n)
	catalogueCount(t, r.catalogue, "episodes", n)
	if len(client.feedSlots) != 0 {
		t.Fatal("feed admission leaked")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// A small XML document can expand into a larger temporary locator context.
// That deployment refusal must not mark the previous archive restricted.
func TestResourceBudgetReferenceExpansion(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	var expanded atomic.Bool
	var b strings.Builder
	b.WriteString(`<x:metadata xml:base="https://example.com/` + strings.Repeat("a", 3000) + `/">`)
	for i := range 1600 {
		fmt.Fprintf(&b, `<x:resource uri="resource-%d"/>`, i)
	}
	b.WriteString(`</x:metadata>`)
	body := func(extra string) string {
		return `<rss xmlns:x="urn:synthetic"><channel><title>Ordinary title</title>` + extra + referenceFixtureMedia + `</channel></rss>`
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		extra := ""
		if expanded.Load() {
			extra = b.String()
		}
		fmt.Fprint(w, body(extra))
	}))
	defer srv.Close()
	client := fixtureCheckedClient(ctx, srv)
	client.budgets = defaultResourceBudgets()
	client.budgets.FeedBytes, client.budgets.FeedItems = 1<<20, 1000
	id, e := createCatalogueSubscription(ctx, r, client, checkedFeedFixtureURL)
	catMust(t, e)
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	expanded.Store(true)
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatal("expanded locator evidence not refused", e)
	}
	catalogueCount(t, r.catalogue, "accepted_items", 1)
	catalogueCount(t, r.catalogue, "media_context_restrictions", 0)
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if after.Generation != before.Generation {
		t.Fatal("refusal changed accepted snapshot")
	}
	entries, e := os.ReadDir(media)
	catMust(t, e)
	if _, e = createCatalogueSubscription(ctx, r, client, "https://example.com/another-feed"); !errors.Is(e, errFeedCapacity) {
		t.Fatal("new oversized reference context not refused", e)
	}
	current, e := os.ReadDir(media)
	catMust(t, e)
	if len(current) != len(entries) {
		t.Fatal("refusal created a directory")
	}
	client.budgets.FeedBytes = 16 << 20
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "media_context_restrictions", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Exercise actual concurrent checked inputs under the named Performance
// vector, not only the size of its admission channel. Keep both parsed
// representations alive through admission refusal and release.
func TestSettingsPerformanceTwoInputs(t *testing.T) {
	ctx := t.Context()
	budget, _ := resourcePreset("performance")
	// Exercise actual concurrent admission in every ordinary and race run.
	// The deep workload additionally fills both inputs to the profile limit.
	items := 12000
	if os.Getenv("PODCAIRN_RECONCILIATION_HISTORY_STRESS") == "1" {
		items = budget.FeedItems
	}
	var b strings.Builder
	b.WriteString(`<rss><channel><title>Synthetic concurrent feeds</title>`)
	for i := range items {
		fmt.Fprintf(&b, `<item><guid>recording-%06d</guid><title>Recording %06d</title><description>%s</description><enclosure url="https://example.invalid/media/%06d.mp3" type="audio/mpeg" length="4096"/></item>`, i, i, strings.Repeat("Detailed notes for a synthetic recording. ", 6), i)
	}
	b.WriteString(`</channel></rss>`)
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, e := z.Write([]byte(b.String()))
	catMust(t, e)
	catMust(t, z.Close())
	b.Reset()
	entered := make(chan struct{}, 2)
	proceed := make(chan struct{})
	var count atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) <= 2 {
			entered <- struct{}{}
			select {
			case <-proceed:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()
	client := fixtureCheckedClient(ctx, server)
	client.budgets = budget
	client.feedSlots = make(chan struct{}, budget.FeedWorkers)
	type result struct {
		feed *RSSFeed
		err  error
	}
	results := make(chan result, 2)
	start := time.Now()
	for range 2 {
		go func() { f, _, _, e := fetchCatalogueSnapshot(client, checkedFeedFixtureURL); results <- result{f, e} }()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(proceed)
			t.Fatal("both inputs did not enter")
		}
	}
	close(proceed)
	if f, _, _, e := fetchCatalogueSnapshot(client, checkedFeedFixtureURL); f != nil || !errors.Is(e, errWriterBusy) {
		f.releaseCapacity()
		t.Fatal("third input admitted", e)
	}
	var held []*RSSFeed
	for range 2 {
		r := <-results
		defer r.feed.releaseCapacity()
		catMust(t, r.err)
		held = append(held, r.feed)
		if len(r.feed.Channel.Items) != items {
			t.Fatal("truncated rich input")
		}
	}
	if len(client.feedSlots) != 2 || count.Load() != 2 {
		t.Fatal("input admission changed during concurrent parse")
	}
	for _, feed := range held {
		feed.releaseCapacity()
	}
	if len(client.feedSlots) != 0 {
		t.Fatal("profile slots leaked")
	}
	t.Logf("Performance admitted two complete %d-item rich inputs in %s", items, time.Since(start))
}

// What the elements of a feed take when they are kept is counted before they
// are built: for the whole feed, and for each episode by itself.
func TestFeedMarkupBudget(t *testing.T) {
	item := `<item><title>T</title><x:note xmlns:x="https://example.invalid/ns" role="a"><x:b/>&lt;text&gt;</x:note></item>`
	feed := func(items int) []byte {
		return []byte(`<rss version="2.0"><channel><title>T</title>` + strings.Repeat(item, items) + `</channel></rss>`)
	}
	total := func(items, limit int) (int, error) {
		refs := &feedReferenceEvidence{markup: feedMarkupBudget{limit: limit, refusal: errFeedCapacity}}
		e := validateXMLWithReferences(feed(items), "rss", "item", 100, maxXMLTokens, refs)
		return refs.markup.total, e
	}
	one, e := total(1, 1<<20)
	catMust(t, e)
	two, e := total(2, 1<<20)
	catMust(t, e)
	var v RSSFeed
	catMust(t, xml.Unmarshal(feed(1), &v))
	if kept := len(v.Channel.Items[0].PublisherMetadata); two-one < kept {
		t.Fatal("less counted than is kept", two-one, kept)
	}
	if _, e = total(2, two-1); !errors.Is(e, errFeedCapacity) {
		t.Fatal(e)
	}
	b := feedMarkupBudget{limit: 1 << 30, refusal: errFeedCapacity}
	catMust(t, b.charge(maxFeedEntryMarkup, true))
	catMust(t, b.charge(maxFeedEntryMarkup, false))
	if e = b.charge(1, true); !errors.Is(e, errXMLBounds) {
		t.Fatal("one episode without a limit", e)
	}
	b.entry = 0
	catMust(t, b.charge(1, true))
}
