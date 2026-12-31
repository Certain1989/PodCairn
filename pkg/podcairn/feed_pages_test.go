package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func pagedFeed(next string, from, to int) []byte {
	var b strings.Builder
	b.WriteString(`<rss xmlns:atom="http://www.w3.org/2005/Atom"><channel><title>Paged show</title><atom:link rel="self" href="https://paged.example/feed"/>`)
	if next != "" {
		fmt.Fprintf(&b, `<atom:link rel="next" href="%s"/>`, strings.ReplaceAll(next, "&", "&amp;"))
	}
	for i := from; i >= to; i-- {
		fmt.Fprintf(&b, `<item><guid isPermaLink="false">item-%d</guid><title>Episode %d</title><enclosure url="audio/%d.mp3" type="audio/mpeg" length="1"/></item>`, i, i, i)
	}
	b.WriteString(`</channel></rss>`)
	return []byte(b.String())
}

type pagedServer struct {
	pages    map[string][]byte
	status   map[string]int
	requests []string
}

func (s *pagedServer) client() fixtureHTTP {
	return func(req *http.Request) (*http.Response, error) {
		key := req.URL.RequestURI()
		s.requests = append(s.requests, req.URL.Host+key)
		body, ok := s.pages[key]
		resp := syntheticResponse(req, body, "application/rss+xml")
		if code := s.status[key]; code != 0 {
			resp.StatusCode = code
		} else if !ok {
			resp.StatusCode = http.StatusNotFound
		}
		return resp, nil
	}
}

func TestPagedFeedIsReadCompletely(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	// Item 3 moved across the boundary between the two requests; the relative
	// next address and enclosures resolve against their own page.
	s := &pagedServer{pages: map[string][]byte{
		"/feed?token=synthetic-secret":           pagedFeed("feed?token=synthetic-secret&page=2", 5, 3),
		"/feed?token=synthetic-secret&page=2":    pagedFeed("https://paged.example/old/last.xml", 3, 2),
		"/old/last.xml":                          pagedFeed("", 1, 1),
		"/other?token=synthetic-secret&unlinked": pagedFeed("", 9, 9),
	}, status: map[string]int{}}
	locator := "https://paged.example/feed?token=synthetic-secret"
	id, e := createCatalogueSubscription(ctx, r, s.client(), locator)
	catMust(t, e)
	facts := func() (items, present, pages int, last string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT observed_item_count,feed_pages,(SELECT count(*) FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.availability='present'),(SELECT current_locator FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.guid='item-1') FROM podcasts p WHERE podcast_id=?`, id).Scan(&items, &pages, &present, &last)
		}))
		return
	}
	if items, present, pages, last := facts(); items != 5 || present != 5 || pages != 3 || last != "https://paged.example/old/audio/1.mp3" {
		t.Fatalf("items=%d present=%d pages=%d last=%s", items, present, pages, last)
	}
	// Page addresses carry the access key like the feed's own address.
	var role string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT role FROM private_locators WHERE podcast_id=? AND value=?`, id, locator+"&page=2").Scan(&role)
	}))
	if role != locatorRoleFeed {
		t.Fatalf("page address role %q", role)
	}
	refresh := func() error { return refreshCatalogue(ctx, r, scopedClient(ctx, s.client(), nil), id, nil) }

	// A later page that fails must not look like withdrawn episodes, and must
	// not keep the pages before it from being read.
	last := s.pages["/old/last.xml"]
	for _, status := range []int{http.StatusBadGateway, http.StatusNotFound, http.StatusOK} {
		s.status["/old/last.xml"] = status
		if status == http.StatusOK {
			s.pages["/old/last.xml"] = []byte("<html>maintenance")
		}
		catMust(t, refresh())
		if items, present, pages, _ := facts(); items != 4 || present != 5 || pages != 2 {
			t.Fatalf("page status %d: items=%d present=%d pages=%d", status, items, present, pages)
		}
	}
	s.pages["/old/last.xml"] = last
	catMust(t, refresh())
	if items, present, pages, _ := facts(); items != 5 || present != 5 || pages != 3 {
		t.Fatalf("recovered page: items=%d present=%d pages=%d", items, present, pages)
	}
	// Only a feed that was read to its end tells what is gone.
	s.pages["/feed?token=synthetic-secret&page=2"] = pagedFeed("", 3, 2)
	catMust(t, refresh())
	if _, present, pages, _ := facts(); present != 4 || pages != 2 {
		t.Fatalf("shorter feed: %d/%d", present, pages)
	}
}

func TestPagedFeedLimits(t *testing.T) {
	read := func(s *pagedServer, limit int) (*RSSFeed, error) {
		feed, _, _, e := fetchFeedPages(s.client(), "https://paged.example/feed", FeedValidators{}, limit, nil)
		return feed, e
	}
	loop := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=2", 4, 3), "/feed?page=2": pagedFeed("/feed", 2, 1)}}
	if feed, e := read(loop, maxFeedPages); e != nil || len(feed.Channel.Items) != 4 || feed.partial || len(loop.requests) != 2 {
		t.Fatalf("loop: %v %v", e, loop.requests)
	}
	same := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=2", 2, 1)}}
	for i := 2; i < 10; i++ {
		same.pages[fmt.Sprintf("/feed?page=%d", i)] = pagedFeed(fmt.Sprintf("/feed?page=%d", i+1), 2, 1)
	}
	if feed, e := read(same, maxFeedPages); e != nil || !feed.partial || len(feed.Channel.Items) != 2 || len(same.requests) != 1+maxRepeatedPages {
		t.Fatalf("repeated page: %v %v", e, same.requests)
	}
	if feed, e := read(same, 1); e != nil || !feed.morePages || len(feed.Channel.Items) != 2 {
		t.Fatalf("first page only: %v", e)
	}
	endless := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=1", 1000, 1000)}}
	for i := 1; i <= maxFeedPages+1; i++ {
		endless.pages[fmt.Sprintf("/feed?page=%d", i)] = pagedFeed(fmt.Sprintf("/feed?page=%d", i+1), 1000-i, 1000-i)
	}
	if _, e := read(endless, maxFeedPages); !errors.Is(e, errFeedCapacity) || len(endless.requests) != maxFeedPages {
		t.Fatalf("endless: %v after %d", e, len(endless.requests))
	}
	unusable := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("ftp://paged.example/2", 2, 1)}}
	if feed, e := read(unusable, maxFeedPages); e != nil || !feed.partial || len(feed.Channel.Items) != 2 {
		t.Fatalf("unusable next address: %v", e)
	}
	// The configured limits hold for all pages together.
	budget := defaultResourceBudgets()
	budget.FeedItems = 3
	first, e := fetchFeedPage(loop.client(), budget, "https://paged.example/feed", FeedValidators{}, nil)
	catMust(t, e)
	first.feed.redirectRefs = first.redirects
	if e = appendFeedPages(loop.client(), budget, first.feed, "https://paged.example/feed", first.effective, first.size, maxFeedPages, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatalf("item limit: %v", e)
	}
	budget = defaultResourceBudgets()
	budget.FeedBytes = first.size + 10
	first, e = fetchFeedPage(loop.client(), budget, "https://paged.example/feed", FeedValidators{}, nil)
	catMust(t, e)
	first.feed.redirectRefs = first.redirects
	if e = appendFeedPages(loop.client(), budget, first.feed, "https://paged.example/feed", first.effective, first.size, maxFeedPages, nil); !errors.Is(e, errFeedCapacity) {
		t.Fatalf("byte limit: %v", e)
	}
}

// The validators cover the first page only, so a correction on an older page
// needs an unconditional read once a day.
func TestOlderFeedPagesAreReadDaily(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	const locator = "https://paged.example/feed"
	s := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=2", 4, 3), "/feed?page=2": pagedFeed("", 2, 1)}, status: map[string]int{}}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.RequestURI() == "/feed" && req.Header.Get("If-None-Match") == `"first"` {
			s.requests = append(s.requests, "unchanged")
			resp := syntheticResponse(req, nil, "")
			resp.StatusCode = http.StatusNotModified
			return resp, nil
		}
		resp, e := s.client()(req)
		if e == nil {
			resp.Header.Set("ETag", `"first"`)
		}
		return resp, e
	})
	id, e := createCatalogueSubscription(ctx, r, client, locator)
	catMust(t, e)
	refresh := func(want string) {
		t.Helper()
		s.requests = nil
		catMust(t, refreshCatalogue(ctx, r, scopedClient(ctx, client, nil), id, nil))
		if got := strings.Join(s.requests, " "); got != want {
			t.Fatalf("requests %q, want %q", got, want)
		}
	}
	const all = "paged.example/feed paged.example/feed?page=2"
	refresh(all) // nothing is remembered after a start
	refresh("unchanged")
	r.olderPagesRead.Store(id, time.Now().Add(-olderPagesInterval))
	refresh(all)
	refresh("unchanged")
	// An incomplete read keeps no validators.
	r.olderPagesRead.Delete(id)
	s.status["/feed?page=2"] = http.StatusNotFound
	refresh(all)
	refresh(all)
}

func TestOlderFeedPageStoppedByUs(t *testing.T) {
	s := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=2", 4, 3), "/feed?page=2": pagedFeed("", 2, 1)}}
	for _, tc := range []struct {
		name    string
		failure error
		stopped bool
	}{
		{"cancelled", context.Canceled, true},
		{"own budget", errBudget, true},
		{"blocked address", errOutboundPolicy, false},
		{"slow page", context.DeadlineExceeded, false},
		{"connection", errOutboundFetch, false},
	} {
		client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			if req.URL.RawQuery != "" {
				return nil, tc.failure
			}
			return s.client()(req)
		})
		feed, _, _, e := fetchFeedPages(client, "https://paged.example/feed", FeedValidators{}, maxFeedPages, nil)
		if tc.stopped {
			if !errors.Is(e, tc.failure) || feed != nil {
				t.Errorf("%s: accepted, %v", tc.name, e)
			}
		} else if e != nil || !feed.partial || len(feed.Channel.Items) != 2 {
			t.Errorf("%s: %v", tc.name, e)
		}
	}
	// The refresh's own deadline is not the time limit of one page.
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if e := ownStop(&checkedClient{ctx: ctx}, errBodyRead); !errors.Is(e, context.DeadlineExceeded) {
		t.Error("own deadline: ", e)
	}
	if e := ownStop(&checkedClient{ctx: t.Context()}, context.DeadlineExceeded); e != nil {
		t.Error("deadline of one page: ", e)
	}
}

// New episodes that are published while a feed is read move the older ones, so
// that a page can bring nothing new. The pages after it still count.
func TestMovedPageDoesNotEndTheFeed(t *testing.T) {
	feed, _, _, e := fetchFeedPages((&pagedServer{pages: map[string][]byte{
		"/feed":        pagedFeed("/feed?page=2", 5, 5),
		"/feed?page=2": pagedFeed("/feed?page=3", 5, 5),
		"/feed?page=3": pagedFeed("/feed?page=4", 4, 4),
		"/feed?page=4": pagedFeed("/feed?page=5", 5, 4),
		"/feed?page=5": pagedFeed("", 3, 1),
	}}).client(), "https://paged.example/feed", FeedValidators{}, maxFeedPages, nil)
	if e != nil || feed.partial || len(feed.Channel.Items) != 5 {
		t.Fatal(e, feed)
	}
	// A page that is sent again takes nothing of the limits.
	body := pagedFeed("/feed?page=2", 5, 1)
	s := &pagedServer{pages: map[string][]byte{"/feed": body, "/feed?page=2": pagedFeed("", 5, 1)}}
	budget := defaultResourceBudgets()
	budget.FeedBytes, budget.FeedItems = len(body)+10, 6
	first, e := fetchFeedPage(s.client(), budget, "https://paged.example/feed", FeedValidators{}, nil)
	catMust(t, e)
	first.feed.redirectRefs = first.redirects
	catMust(t, appendFeedPages(s.client(), budget, first.feed, "https://paged.example/feed", first.effective, first.size, maxFeedPages, nil))
	if len(first.feed.Channel.Items) != 5 || first.feed.partial {
		t.Fatal("repeated page", len(first.feed.Channel.Items))
	}
}

// What the publisher added to an item between two pages belongs to it too.
func TestItemOnTwoPagesKeepsBothDeclarations(t *testing.T) {
	page := func(next, more string) []byte {
		s := string(pagedFeed(next, 1, 1))
		s = strings.Replace(s, "<rss ", `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" `, 1)
		return []byte(strings.Replace(s, "</item>", more+"</item>", 1))
	}
	const both = `<podcast:transcript url="a.vtt" type="text/vtt"/><podcast:person img="p.jpg">First</podcast:person><itunes:episode>1</itunes:episode><itunes:image href="https://paged.example/one.jpg"/>`
	s := &pagedServer{pages: map[string][]byte{
		"/feed":        page("/feed?page=2", both),
		"/feed?page=2": page("", both+`<podcast:transcript url="b.srt" type="application/srt"/><podcast:chapters url="c.json" type="application/json+chapters"/><podcast:person>Second</podcast:person><itunes:season>2</itunes:season><podcast:alternateEnclosure type="audio/opus" length="5"><podcast:source uri="https://paged.example/1.opus"/></podcast:alternateEnclosure>`),
	}}
	read := func() RSSItem {
		t.Helper()
		feed, _, _, e := fetchFeedPages(s.client(), "https://paged.example/feed", FeedValidators{}, maxFeedPages, nil)
		if e != nil || len(feed.Channel.Items) != 1 {
			t.Fatal(e)
		}
		return feed.Channel.Items[0]
	}
	item := read()
	for _, v := range []struct {
		in, want string
		n        int
	}{
		{item.CompanionJSON, "https://paged.example/a.vtt", 1}, {item.CompanionJSON, "https://paged.example/b.srt", 1}, {item.CompanionJSON, "https://paged.example/c.json", 1},
		{item.PublisherMetadata, `"First"`, 1}, {item.PublisherMetadata, `"Second"`, 1}, {item.PublisherMetadata, `"episode"`, 1}, {item.PublisherMetadata, `"season"`, 1}, {item.PublisherMetadata, `"alternateEnclosure"`, 1},
		{item.AlternateJSON, "1.opus", 1},
	} {
		if n := strings.Count(v.in, v.want); n != v.n {
			t.Errorf("%s: %d in %s", v.want, n, v.in)
		}
	}
	// The other way round nothing is lost either, and no second value appears.
	s.pages["/feed"], s.pages["/feed?page=2"] = page("/feed?page=2", `<itunes:episode>7</itunes:episode>`), page("", both)
	if item = read(); !strings.Contains(item.CompanionJSON, "a.vtt") || strings.Count(item.PublisherMetadata, `"episode"`) != 1 || !strings.Contains(item.PublisherMetadata, `"7"`) || item.ITunesImage.Href == "" {
		t.Fatalf("%+v", item)
	}
	s.pages["/feed"], s.pages["/feed?page=2"] = page("/feed?page=2", `<itunes:image href="https://paged.example/one.jpg"/>`), page("", `<itunes:image href="https://paged.example/two.jpg"/>`)
	if item = read(); item.ITunesImage.Href != "https://paged.example/one.jpg" || !strings.Contains(item.CompanionJSON, "two.jpg") {
		t.Fatalf("%+v", item)
	}
	// A relative photo belongs to the page that names it.
	s.pages["/feed"], s.pages["/old/last.xml"] = page("/old/last.xml", ""), page("", `<podcast:person img="p.jpg">First</podcast:person>`)
	s.pages["/old/last.xml"] = []byte(strings.Replace(string(s.pages["/old/last.xml"]), `"audio/`, `"/audio/`, 1))
	photos, e := publisherSupplements(read().PublisherMetadata, "https://paged.example/feed", false, "")
	if e != nil || len(photos) != 1 || photos[0].locator != "https://paged.example/old/p.jpg" {
		t.Fatal(e, photos)
	}
	// The limit holds for both together, and says so.
	var many strings.Builder
	for i := range maxEpisodeCompanionDeclarations {
		fmt.Fprintf(&many, `<podcast:transcript url="%d.vtt" type="text/vtt"/>`, i)
	}
	s.pages["/feed"], s.pages["/feed?page=2"] = page("/feed?page=2", both), page("", many.String())
	if item = read(); !item.CompanionOverflow || !item.CompanionOverflowUnknown || strings.Count(item.CompanionJSON, `"transcript"`) != maxEpisodeCompanionDeclarations {
		t.Fatal(item.CompanionOverflow, item.CompanionOverflowUnknown)
	}
}

// What repeated pages add to the same episodes counts against the size limit.
func TestAdditionsOfRepeatedPagesCount(t *testing.T) {
	page := func(n int) []byte {
		next := fmt.Sprintf("/feed?page=%d", n+1)
		if n == 3 {
			next = ""
		}
		return []byte(strings.Replace(string(pagedFeed(next, 1, 1)), "</item>", fmt.Sprintf(`<person xmlns="https://podcastindex.org/namespace/1.0">%d%s</person></item>`, n, strings.Repeat("x", 4000)), 1))
	}
	s := &pagedServer{pages: map[string][]byte{"/feed": page(1), "/feed?page=2": page(2), "/feed?page=3": page(3)}}
	read := func(limit int) error {
		budget := defaultResourceBudgets()
		budget.FeedBytes = limit
		first, e := fetchFeedPage(s.client(), budget, "https://paged.example/feed", FeedValidators{}, nil)
		catMust(t, e)
		first.feed.redirectRefs = first.redirects
		return appendFeedPages(s.client(), budget, first.feed, "https://paged.example/feed", first.effective, first.size, maxFeedPages, nil)
	}
	if e := read(10000); !errors.Is(e, errFeedCapacity) {
		t.Fatal("kept more than the limit", e)
	}
	catMust(t, read(20000))
	// So does every other thing that is kept, whatever it is.
	for name, more := range map[string]string{
		"picture":  `<image xmlns="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://paged.example/%s.jpg"/>`,
		"media":    `<thumbnail xmlns="http://search.yahoo.com/mrss/" url="https://paged.example/%s.jpg"/>`,
		"duration": `<duration xmlns="http://www.itunes.com/dtds/podcast-1.0.dtd">%s</duration>`,
		"notes":    `<encoded xmlns="http://purl.org/rss/1.0/modules/content/">%s</encoded>`,
	} {
		first := []byte(strings.Replace(string(pagedFeed("/feed?page=2", 1, 1)), "<item>", "<description>"+strings.Repeat("d", 2000)+"</description><item>", 1))
		s.pages["/feed"] = first
		s.pages["/feed?page=2"] = []byte(strings.Replace(string(pagedFeed("", 1, 1)), "</item>", fmt.Sprintf(more, strings.Repeat("1", 900))+"</item>", 1))
		if e := read(len(first) + 100); !errors.Is(e, errFeedCapacity) {
			t.Errorf("%s: kept without being counted: %v", name, e)
		}
	}
}

// Every text of an item counts for the limit of all pages.
func TestKeptSizeCountsEveryText(t *testing.T) {
	var item RSSItem
	texts := 0
	var fill func(reflect.Value, string)
	fill = func(v reflect.Value, name string) {
		switch {
		case !v.CanSet(), name == "AudioFormat", name == "Enclosure.Length", name == "Enclosure.Type":
			// Not from the publisher, or limited by itself.
		case v.Kind() == reflect.String:
			v.SetString(strings.Repeat("x", 100))
			if texts++; item.keptSize() != 100*texts {
				t.Fatal("not counted:", name)
			}
		case v.Kind() == reflect.Struct:
			for i := range v.NumField() {
				fill(v.Field(i), strings.TrimPrefix(name+"."+v.Type().Field(i).Name, "."))
			}
		}
	}
	fill(reflect.ValueOf(&item).Elem(), "")
	if texts < 15 {
		t.Fatal("nothing was tried", texts)
	}
}

// The items of all pages together have one limit, also for the address of the
// page that belongs to a relative one.
func TestItemsOfAllPagesShareOneLimit(t *testing.T) {
	const pages = 10
	s := &pagedServer{pages: map[string][]byte{}}
	address := func(n int) string { return fmt.Sprintf("/feed?page=%d&%s", n, strings.Repeat("a", 4000)) }
	raw := 0
	for n := 1; n <= pages; n++ {
		next := ""
		if n < pages {
			next = address(n + 1)
		}
		page := []byte(strings.ReplaceAll(string(pagedFeed(next, 20*n, 20*n-19)), "</item>", `<person xmlns="https://podcastindex.org/namespace/1.0" img="p">A</person></item>`))
		s.pages[address(n)], raw = page, raw+len(page)
	}
	budget := defaultResourceBudgets()
	read := func() (*RSSFeed, error) {
		first, e := fetchFeedPage(s.client(), budget, "https://paged.example"+address(1), FeedValidators{}, nil)
		catMust(t, e)
		first.feed.redirectRefs = first.redirects
		return first.feed, appendFeedPages(s.client(), budget, first.feed, "https://paged.example"+address(1), first.effective, first.size, maxFeedPages, nil)
	}
	feed, e := read()
	catMust(t, e)
	kept := 0
	for i := range feed.Channel.Items {
		kept += feed.Channel.Items[i].keptSize()
	}
	for _, limit := range []int{kept / 3, kept / 5} {
		if raw > limit {
			t.Fatal("the pages have to be small enough for the other limit", raw, kept)
		}
		budget.FeedBytes = limit
		if _, e = read(); errors.Is(e, errFeedCapacity) != (4*limit < kept) {
			t.Fatalf("limit %d with %d kept: %v", limit, kept, e)
		}
	}
}
