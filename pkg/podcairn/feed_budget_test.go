package podcairn

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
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
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	n := 12000
	note := strings.Repeat("Detailed discussion of a synthetic recording and its historical setting. ", 9)
	if os.Getenv("PODCAIRN_RICH_FEED_STRESS") == "1" {
		n = 100000
		note = strings.Repeat("Discussion of a synthetic recording and its historical setting. ", 3)
	}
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
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errBodyLimit) {
		t.Fatal("low byte budget accepted", e)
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
	client.budgets.FeedItems = maxFeedItems
	if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatal("lower budget did not refuse next fetch", e)
	}
	catalogueCount(t, r.catalogue, "accepted_items", n)
	catalogueCount(t, r.catalogue, "episodes", n)
	if len(client.feedSlots) != 0 {
		t.Fatal("feed admission leaked")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
