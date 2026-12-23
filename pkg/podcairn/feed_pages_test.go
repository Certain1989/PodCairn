package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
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
	same := &pagedServer{pages: map[string][]byte{"/feed": pagedFeed("/feed?page=2", 2, 1), "/feed?page=2": pagedFeed("/feed?page=3", 2, 1), "/feed?page=3": pagedFeed("/feed?page=4", 2, 1)}}
	if feed, e := read(same, maxFeedPages); e != nil || !feed.partial || len(feed.Channel.Items) != 2 || len(same.requests) != 2 {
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
