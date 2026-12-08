package podcairn

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseFeedSimple(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_simple.xml")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	feed, err := ParseFeed(data)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}

	ch := feed.Channel
	if ch.Title != "Test Podcast" {
		t.Errorf("Title = %q, want %q", ch.Title, "Test Podcast")
	}
	if ch.Description != "A test podcast for unit tests." {
		t.Errorf("Description = %q", ch.Description)
	}
	if ch.Language != "en" {
		t.Errorf("Language = %q, want %q", ch.Language, "en")
	}
	if ch.ImageURL() != "https://example.com/cover.jpg" {
		t.Errorf("ImageURL = %q", ch.ImageURL())
	}
	if len(ch.Items) != 2 {
		t.Fatalf("got %d items, want 2", len(ch.Items))
	}

	ep := ch.Items[0]
	if ep.Title != "Episode 2: The Second" {
		t.Errorf("Items[0].Title = %q", ep.Title)
	}
	if ep.GUID != "ep-guid-002" {
		t.Errorf("Items[0].GUID = %q", ep.GUID)
	}
	if ep.Enclosure.URL != "https://example.com/ep2.mp3" {
		t.Errorf("Items[0].Enclosure.URL = %q", ep.Enclosure.URL)
	}
	if ep.Enclosure.Type != "audio/mpeg" {
		t.Errorf("Items[0].Enclosure.Type = %q", ep.Enclosure.Type)
	}
}

func TestParseFeedXML11(t *testing.T) {
	data := []byte(`<?xml version="1.1" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>XML 1.1 Feed</title>
    <item>
      <title>Episode</title>
      <guid>ep-1</guid>
      <enclosure url="https://example.com/ep.mp3" type="audio/mpeg"/>
    </item>
  </channel>
</rss>`)

	feed, err := ParseFeed(data)
	if err != nil {
		t.Fatalf("ParseFeed with XML 1.1: %v", err)
	}
	if feed.Channel.Title != "XML 1.1 Feed" {
		t.Errorf("Title = %q", feed.Channel.Title)
	}
}

func TestParseFeedITunes(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_itunes.xml")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	feed, err := ParseFeed(data)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}

	ch := feed.Channel
	if ch.Author() != "Podcast Author" {
		t.Errorf("Author = %q, want %q", ch.Author(), "Podcast Author")
	}
	if ch.ITunesImage != "https://example.com/itunes-cover.jpg" {
		t.Errorf("ITunesImage = %q, want itunes image", ch.ITunesImage)
	}
	if ch.ImageURL() != "https://example.com/itunes-cover.jpg" {
		t.Errorf("ImageURL() = %q, want itunes image preferred", ch.ImageURL())
	}
	if ch.Language != "de" {
		t.Errorf("Language = %q, want %q", ch.Language, "de")
	}

	if len(ch.Items) != 2 {
		t.Fatalf("got %d items, want 2", len(ch.Items))
	}

	ep := ch.Items[0]
	if ep.ITunesDuration != "01:23:45" {
		t.Errorf("ITunesDuration = %q", ep.ITunesDuration)
	}
	if ep.ITunesImage.Href != "https://example.com/ep-cover.jpg" {
		t.Errorf("ITunesImage = %q", ep.ITunesImage.Href)
	}

	// Second episode has m4a enclosure.
	ep2 := ch.Items[1]
	if ep2.Enclosure.Type != "audio/x-m4a" {
		t.Errorf("Items[1].Enclosure.Type = %q", ep2.Enclosure.Type)
	}
}

func TestParsePubDate(t *testing.T) {
	want := time.Date(2025, 3, 3, 14, 30, 0, 0, time.UTC)

	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{"RFC1123Z", "Mon, 03 Mar 2025 14:30:00 +0000", want},
		{"RFC1123", "Mon, 03 Mar 2025 14:30:00 GMT", want},
		{"RFC3339", "2025-03-03T14:30:00Z", want},
		{"single digit day", "Mon, 3 Mar 2025 14:30:00 +0000", want},
		{"empty", "", time.Time{}},
		{"garbage", "not a date", time.Time{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParsePubDate(tt.input)
			if !got.Equal(tt.want) {
				t.Errorf("ParsePubDate(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseFeedDates(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_dates.xml")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	feed, err := ParseFeed(data)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}

	if got := len(feed.Channel.Items); got != 5 {
		t.Fatalf("parsed %d items, want 5", got)
	}
	want := time.Date(2025, 3, 3, 14, 30, 0, 0, time.UTC)

	for i, item := range feed.Channel.Items {
		got := ParsePubDate(item.PubDate)
		if i < 4 {
			// First 4 items should all parse to the same time.
			if !got.Equal(want) {
				t.Errorf("Items[%d] %q: parsed to %v, want %v", i, item.Title, got, want)
			}
		} else {
			// "No Date" item should parse to zero time.
			if !got.IsZero() {
				t.Errorf("Items[%d] %q: expected zero time, got %v", i, item.Title, got)
			}
		}
	}
}

const checkedFeedFixtureURL = "https://example.com/feed"

func TestFetchFeed(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_simple.xml")
	catMust(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write(data)
	}))
	defer srv.Close()
	feed, effective, _, err := fetchCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL)
	catMust(t, err)
	if feed.Channel.Title != "Test Podcast" || effective != checkedFeedFixtureURL {
		t.Fatal("wrong feed or scope")
	}
}

func TestFetchFeedError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if f, _, _, err := fetchCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL); err == nil || f != nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestFetchFeedConditionalSendsValidators(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_simple.xml")
	catMust(t, err)
	want := FeedValidators{ETag: `"abc123"`, LastModified: "Tue, 21 Oct 2025 07:28:00 GMT"}
	seen := make(chan FeedValidators, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := FeedValidators{ETag: r.Header.Get("If-None-Match"), LastModified: r.Header.Get("If-Modified-Since")}
		seen <- v
		w.Header().Set("ETag", want.ETag)
		w.Header().Set("Last-Modified", want.LastModified)
		if v == want {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	client := fixtureCheckedClient(t.Context(), srv)
	feed, effective, validators, err := fetchCatalogueSnapshot(client, checkedFeedFixtureURL)
	catMust(t, err)
	if feed == nil || effective != checkedFeedFixtureURL || validators != want || <-seen != (FeedValidators{}) {
		t.Fatal("initial snapshot or validators wrong")
	}
	feed, effective, next, err := fetchScopedCatalogueSnapshot(client, checkedFeedFixtureURL, validators)
	catMust(t, err)
	if feed != nil || effective != checkedFeedFixtureURL || next != want || <-seen != want {
		t.Fatal("conditional scope or validators wrong")
	}
}

// A bare 304 must preserve the durable validators of the accepted snapshot.
func TestFetchFeedConditionalKeepsValidatorsOnBare304(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	want := FeedValidators{ETag: `"kept"`, LastModified: "Tue, 21 Oct 2025 07:28:00 GMT"}
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if requests.Add(1) > 1 {
			if req.Header.Get("If-None-Match") != want.ETag || req.Header.Get("If-Modified-Since") != want.LastModified {
				t.Error("durable validators absent")
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", want.ETag)
		w.Header().Set("Last-Modified", want.LastModified)
		w.Write([]byte(`<rss><channel><title>Recording archive</title></channel></rss>`))
	}))
	defer srv.Close()
	client := fixtureCheckedClient(ctx, srv)
	id, err := createCatalogueSubscription(ctx, r, client, checkedFeedFixtureURL)
	catMust(t, err)
	for range 2 {
		catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	}
	if requests.Load() != 3 {
		t.Fatal("expected three wire requests")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		p, e := loadFeedControl(ctx, q, id)
		if e == nil && (p.etag != want.ETag || p.lastModified != want.LastModified) {
			t.Fatal("durable validators lost on 304")
		}
		return e
	}))
}

// A quiet 200 preserves the durable validator without writing the catalogue;
// a newly accepted generation takes its validators from the new response.
func TestFetchFeedConditionalClearsValidatorsWhenServerStopsSendingThem(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		title := "Recording archive"
		switch requests.Add(1) {
		case 1:
			w.Header().Set("ETag", `"v1"`)
		case 2, 3:
			if req.Header.Get("If-None-Match") != `"v1"` {
				t.Error("accepted validator missing")
			}
		case 4:
			if req.Header.Get("If-None-Match") != "" {
				t.Error("stale validator resent after new generation")
			}
		}
		if requests.Load() >= 3 {
			title = "Updated recording archive"
		}
		fmt.Fprintf(w, `<rss><channel><title>%s</title></channel></rss>`, title)
	}))
	defer srv.Close()
	client := fixtureCheckedClient(ctx, srv)
	id, err := createCatalogueSubscription(ctx, r, client, checkedFeedFixtureURL)
	catMust(t, err)
	for range 3 {
		catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	}
	if requests.Load() != 4 {
		t.Fatal("expected four wire requests")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		p, e := loadFeedControl(ctx, q, id)
		if e == nil && (p.etag != "" || p.lastModified != "") {
			t.Fatal("obsolete validator retained in new generation")
		}
		return e
	}))
}

// Exercise the checked production request and response path rather than
// validating the bounded-header helper in isolation.
func TestFetchFeedConditionalDropsOversizedValidators(t *testing.T) {
	for _, n := range []int{maxValidatorLen, maxValidatorLen + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			value := strings.Repeat("a", n)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("ETag", value)
				w.Header().Set("Last-Modified", value)
				w.Write([]byte(`<rss><channel><title>Series</title></channel></rss>`))
			}))
			defer srv.Close()
			_, _, got, err := fetchCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL)
			catMust(t, err)
			want := FeedValidators{}
			if n == maxValidatorLen {
				want = FeedValidators{ETag: value, LastModified: value}
			}
			if got != want {
				t.Fatal("validator bound not enforced")
			}
		})
	}
}

func TestFetchFeedConditionalDropsFutureLastModified(t *testing.T) {
	past := time.Now().AddDate(0, 0, -1).UTC().Format(http.TimeFormat)
	future := time.Now().AddDate(4, 0, 0).UTC().Format(http.TimeFormat)
	for _, tc := range []struct{ sent, want string }{{past, past}, {future, ""}} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Last-Modified", tc.sent)
			w.Write([]byte(`<rss><channel><title>Series</title></channel></rss>`))
		}))
		_, _, got, err := fetchCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL)
		srv.Close()
		catMust(t, err)
		if got.LastModified != tc.want {
			t.Fatal("date validator admission")
		}
	}
}

// Preserve the existing bounded opaque validator policy for nonstandard dates.
func TestFetchFeedConditionalKeepsUnparseableLastModified(t *testing.T) {
	const odd = "not-a-http-date"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Last-Modified", odd)
		w.Write([]byte(`<rss><channel><title>Series</title></channel></rss>`))
	}))
	defer srv.Close()
	_, _, got, err := fetchCatalogueSnapshot(fixtureCheckedClient(t.Context(), srv), checkedFeedFixtureURL)
	catMust(t, err)
	if got.LastModified != odd {
		t.Fatal("bounded opaque validator changed")
	}
}

func TestRSSChannelStructureAndEncoding(t *testing.T) {
	for _, raw := range []string{`<rss/>`, `<rss><channel/><channel/></rss>`, `<rss><other><channel/></other></rss>`, `<rss><channel><channel/></channel></rss>`, `<rss xmlns:x="urn:synthetic"><x:channel/></rss>`, `<rss xmlns:x="urn:synthetic"><channel/><x:channel/></rss>`, `<?xml version="1.0" encoding="unknown"?><rss><channel/></rss>`, `<?xml version="1.0" encoding="UTF-8"?><rss><channel><title>` + "\xff" + `</title></channel></rss>`} {
		if _, e := ParseFeed([]byte(raw)); e == nil {
			t.Errorf("invalid RSS accepted: %q", raw)
		}
	}
	for _, raw := range []string{`<rss><channel/></rss>`, `<?xml version="1.0" encoding="ISO-8859-1"?><rss><channel><title>Caf` + "\xe9" + `</title><item><guid>one</guid><enclosure url="https://example.invalid/audio.mp3"/></item></channel></rss>`} {
		feed, e := ParseFeed([]byte(raw))
		if e != nil {
			t.Errorf("valid RSS rejected: %v", e)
			continue
		}
		if strings.Contains(raw, "ISO-8859-1") && (feed.Channel.Title != "Café" || len(feed.Channel.Items) != 1 || feed.Channel.Items[0].Enclosure.URL != "https://example.invalid/audio.mp3") {
			t.Errorf("legacy encoding lost content: %+v", feed.Channel)
		}
	}
}
