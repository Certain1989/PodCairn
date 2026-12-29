package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func salvageFeed(items ...string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><!-- <channel> <item>no</item> --><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:x="a>b"><channel><title>Example</title>` + strings.Join(items, "\n") + `</channel></rss>`)
}

func salvageItem(n int) string {
	return fmt.Sprintf(`<item><title>Good %d</title><guid>good-%d</guid><pubDate>Mon, 05 Jan 2026 0%d:00:00 GMT</pubDate><itunes:summary>x</itunes:summary><description><![CDATA[An <item> in a text </item>]]></description><enclosure url="https://example.invalid/%d.mp3" type="audio/mpeg" length="5"/></item>`, n, n, n, n)
}

func TestDamagedFeedEntryLeftOut(t *testing.T) {
	const audio = `<enclosure url="https://example.invalid/x.mp3"/></item>`
	for name, bad := range map[string]string{
		"two titles":        `<item><title>A</title><title>B</title><guid>x</guid>` + audio,
		"title with markup": `<item><title>A <b>bold</b></title><guid>x</guid>` + audio,
		"two guids":         `<item><title>A</title><guid>x</guid><guid>y</guid>` + audio,
		"long guid":         `<item><title>A</title><guid>` + strings.Repeat("g", 33000) + `</guid>` + audio,
		"bad percent":       `<item><title>A</title><guid>x</guid><enclosure url="https://example.invalid/100%.mp3"/></item>`,
		"broken address":    "<item><title>A</title><guid>x</guid><enclosure url=\"https://example.invalid/\xe9.mp3\"/></item>",
		"broken GUID":       "<item><title>A</title><guid>x\xe9</guid>" + audio,
		"wrong nesting":     `<item><title>A</guid><guid>x</title>` + audio,
		"open quote":        `<item><title>A</title><guid isPermaLink="false>x</guid></item>`,
		"open CDATA":        `<item><title><![CDATA[A</title><guid>x</guid></item>`,
		"deep nesting":      `<item><title>A</title><guid>x</guid><description>` + strings.Repeat("<div>", 70) + strings.Repeat("</div>", 70) + `</description>` + audio,
	} {
		t.Run(name, func(t *testing.T) {
			// The last entry has no CDATA, which would end an open one.
			feed, e := parseFeedScoped(salvageFeed(salvageItem(1), salvageItem(2), bad, `<item><title>Good 3</title><guid>good-3</guid></item>`), nil, "https://example.invalid/feed")
			catMust(t, e)
			var got []string
			for _, item := range feed.Channel.Items {
				got = append(got, item.GUID)
			}
			if strings.Join(got, " ") != "good-1 good-2 good-3" || !feed.partial || feed.omitted != 1 {
				t.Fatal(got, feed.partial, feed.omitted)
			}
		})
	}
}

// Slips with one possible reading are repaired; the entry is complete, and its
// identity is the one that a corrected feed has.
func TestFeedTextRepaired(t *testing.T) {
	for name, c := range map[string]struct{ title, want, url string }{
		"ampersand":          {`Q & A &c &nbsp;&amp; &unknown; &#38;`, "Q & A &c \u00a0& &unknown; &", "a=1&b=2&copy=3"},
		"control characters": {"A\x0b\x00B&#11;C&#x1F600;", "ABC\U0001f600", "a=1"},
		"broken UTF-8":       {"Caf\xe9 Café", "Caf\ufffd Café", "a=1"},
		"inside CDATA":       {"<![CDATA[Q & A &#11; \x01]]> & B", "Q & A &#11;  & B", "a=1"},
	} {
		t.Run(name, func(t *testing.T) {
			item := `<item><title>` + c.title + `</title><guid>x</guid><enclosure url="https://example.invalid/x.mp3?` + c.url + `"/></item>`
			feed, e := parseFeedScoped(salvageFeed(salvageItem(1), item, salvageItem(2)), nil, "https://example.invalid/feed")
			catMust(t, e)
			if len(feed.Channel.Items) != 3 || feed.partial || feed.omitted != 0 {
				t.Fatal(len(feed.Channel.Items), feed.partial, feed.omitted)
			}
			if got := feed.Channel.Items[1]; got.Title != c.want || got.Enclosure.URL != "https://example.invalid/x.mp3?"+c.url {
				t.Fatalf("%q %q", got.Title, got.Enclosure.URL)
			}
		})
	}
	// Bytes of another encoding are not UTF-8 slips.
	legacy := strings.Replace(string(salvageFeed(salvageItem(1), "<item><title>Caf\xe9 & B</title><guid>x</guid></item>")), "UTF-8", "ISO-8859-1", 1)
	feed, e := ParseFeed([]byte(legacy))
	catMust(t, e)
	if got := feed.Channel.Items[1].Title; got != "Café & B" {
		t.Fatalf("%q", got)
	}
}

func TestDamagedFeedStillRefused(t *testing.T) {
	bad := `<item><title>A</title><title>B</title></item>`
	for name, data := range map[string][]byte{
		"no sound entry":   salvageFeed(bad),
		"damaged channel":  []byte(strings.Replace(string(salvageFeed(salvageItem(1), bad)), "<title>Example", "<title>Exam</guid>ple", 1)),
		"cut off":          salvageFeed(salvageItem(1), salvageItem(2))[:len(salvageFeed(salvageItem(1)))+20],
		"text, not a feed": []byte("<html><item></item></html>"),
	} {
		if feed, e := ParseFeed(data); e == nil {
			t.Errorf("%s: accepted %d entries", name, len(feed.Channel.Items))
		}
	}
	// A limit is reported as such, and never met by leaving entries out.
	budget := defaultResourceBudgets()
	budget.FeedItems = 1
	if _, e := parseFeedScopedWithBudgets(salvageFeed(salvageItem(1), salvageItem(2), bad), http.Header{}, "", budget); !errors.Is(e, errFeedCapacity) && !errors.Is(e, errXMLBounds) {
		t.Fatal(e)
	}
	feed, e := ParseFeed(salvageFeed(salvageItem(1)))
	if e != nil || feed.partial || feed.omitted != 0 {
		t.Fatal("sound feed changed", e)
	}
}

// What a damaged entry may have said about its episode is never guessed, and
// another entry that shares its GUID or its audio waits with it.
func TestDamagedEntryIdentityNeverGuessed(t *testing.T) {
	const audio = `<enclosure url="https://example.invalid/x.mp3"/></item>`
	enclosure := func(url string) string {
		return `<item><title>A</title><guid>x</guid><enclosure url="` + url + `"/></item>`
	}
	for name, bad := range map[string][]string{
		"control character in GUID":    {"<item><title>A</title><guid>x\x01</guid>" + audio},
		"control character in CDATA":   {"<item><title>A</title><guid><![CDATA[x\x01]]></guid>" + audio},
		"invalid character in GUID":    {"<item><title>A</title><guid>x&#11;</guid>" + audio},
		"control character in address": {enclosure("https://example.invalid/x\x01.mp3")},
		"unfinished reference":         {enclosure("https://example.invalid/x.mp3?a=1&amp")},
		"unfinished number":            {enclosure("https://example.invalid/x.mp3?a=1&#38")},
		"control character in date":    {"<item><title>A</title><guid>x</guid><pubDate>\x01</pubDate>" + audio},
		"open quote before":            {`<item><title>A</title><guid isPermaLink="false>x</guid></item>`, "<item><title>A</title><guid>y\x01</guid>" + audio},
		"same GUID":                    {`<item><title>A</title><title>B</title><guid>x</guid></item>`, `<item><title>A</title><guid> x </guid><enclosure url="https://example.invalid/y.mp3"/></item>`},
		"same second GUID":             {`<item><title>A</title><guid>y</guid><guid><![CDATA[x]]></guid></item>`, `<item><title>A</title><guid>x</guid>` + audio},
		"same audio":                   {"<item><title>A</title><guid>\x01</guid>" + audio, `<item><title>A</title><guid>x</guid>` + audio},
		"same relative audio":          {`<item><title>A</title><title>B</title><enclosure url='/x.mp3'/></item>`, `<item><title>A</title><guid>x</guid>` + audio},
		"relative under a base":        {`<item xml:base="https://media.invalid/a/"><title>A</title><title>B</title><enclosure url="show/x.mp3?v=1"/></item>`, `<item><title>A</title><guid>x</guid><enclosure url="https://media.invalid/a/show/x.mp3?v=1"/></item>`},
		"base of the enclosure":        {`<item><title>A</title><title>B</title><enclosure xml:base="https://media.invalid/b/" url="?v=1"/></item>`, `<item xml:base="https://media.invalid/b/"><title>A</title><guid>x</guid><enclosure url="?v=1"/></item>`},
		"sound entry with a long GUID": {`<item><title>A</title><guid>` + strings.Repeat("g", 33000) + `</guid>` + audio, `<item><title>A</title><guid>x</guid>` + audio},
	} {
		t.Run(name, func(t *testing.T) {
			items := append(append([]string{salvageItem(1)}, bad...), salvageItem(2))
			feed, e := parseFeedScoped(salvageFeed(items...), nil, "https://example.invalid/feed")
			catMust(t, e)
			if got := feed.Channel.Items; len(got) != 2 || got[0].GUID != "good-1" || got[1].GUID != "good-2" || !feed.partial || feed.omitted != len(bad) {
				t.Fatal(len(got), feed.partial, feed.omitted)
			}
		})
	}
	// The base of the feed itself, and one that another page does not have.
	inherited := strings.Replace(string(salvageFeed(salvageItem(1), `<item><title>A</title><title>B</title><enclosure url="x.mp3"/></item>`)), "<channel>", `<channel xml:base="https://media.invalid/">`, 1)
	page, e := parseFeedScoped([]byte(inherited), nil, "https://example.invalid/feed")
	catMust(t, e)
	other, e := parseFeedScoped(salvageFeed(salvageItem(2), `<item><title>A</title><enclosure url="https://media.invalid/x.mp3"/></item>`), nil, "https://example.invalid/feed?page=2")
	catMust(t, e)
	page.Channel.Items = append(page.Channel.Items, other.Channel.Items...)
	if !page.leaveOutUnusable(page.left) || len(page.Channel.Items) != 2 || page.omitted != 2 {
		t.Fatal("conflict across pages", len(page.Channel.Items), page.omitted)
	}
	if _, e := parseFeedScoped(salvageFeed(`<item><title>A</title><title>B</title><guid>good-1</guid></item>`, salvageItem(1)), nil, "https://example.invalid/feed"); e == nil {
		t.Fatal("accepted the only entry although another one contradicts it")
	}
	head := strings.Replace(string(salvageFeed(salvageItem(1))), "</title>", "</title><link>https://example.invalid/\x01</link>", 1)
	if _, e := ParseFeed([]byte(head)); e == nil {
		t.Fatal("changed an address of the feed itself")
	}
}

// Neither repairs nor omissions reach around the limits of a feed, and hostile
// documents cost no more than a bounded number of bytes read.
func TestDamagedFeedKeepsLimits(t *testing.T) {
	bad := `<item><title>A</title><title>B</title></item>`
	budget := defaultResourceBudgets()
	budget.FeedItems = 2
	for name, items := range map[string][]string{
		"damaged entries count":        {bad, salvageItem(1), bad},
		"damage before the last entry": {salvageItem(1), "<item><title>A & B</title></item>", salvageItem(2)},
	} {
		if _, e := parseFeedScopedWithBudgets(salvageFeed(items...), http.Header{}, "", budget); !errors.Is(e, errFeedCapacity) {
			t.Error(name, e)
		}
	}
	read := 0
	items := strings.Repeat(bad, 100)
	data := salvageFeed(items)
	head := feedElementEnd(data, "<channel")
	if _, _, ok := withoutDamagedEntries(data, head, 10*(head+len(bad)), func([]byte) bool { read++; return true }); ok || read != 10 {
		t.Fatal(ok, read)
	}
	// The time that a sound feed of 8 MiB takes on this machine and build. A
	// damaged one of that size may read 128 MiB again; without the bound the
	// long head alone would mean hundreds of GiB.
	start := time.Now()
	if _, e := ParseFeed(salvageFeed(salvageItem(1), "<!--"+strings.Repeat("y", 4<<20)+"-->", strings.Repeat("<x:a>text</x:a>", 280000))); e != nil {
		t.Fatal(e)
	}
	limit := max(20*time.Second, 10*time.Since(start))
	for name, hostile := range map[string]string{
		"open comments":   strings.Repeat("<!--", 2<<20),
		"open CDATA":      strings.Repeat("<![CDATA[", 1<<20),
		"open enclosures": "<item>" + strings.Repeat("<enclosure ", 700000) + "</item>",
		"open GUIDs":      "<item>" + strings.Repeat("<guid>", 1<<20) + "</item>",
		"long head":       strings.Repeat(bad, 90000),
	} {
		start := time.Now()
		data := string(salvageFeed(hostile, salvageItem(1)))
		if name == "long head" {
			data = strings.Replace(data, `xmlns:x="`, `xmlns:x="`+strings.Repeat("y", 4<<20), 1)
		}
		if _, e := ParseFeed([]byte(data)); name == "long head" && e == nil {
			t.Error("examined every entry below a long head")
		}
		if d := time.Since(start); d > limit {
			t.Error(name, d, limit)
		}
	}
}

// An episode's absence is dated once a complete feed no longer shows it, and
// only if it was there before.
func TestFeedAbsenceDated(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	for generation, step := range []struct {
		items []string
		dated int
	}{
		{[]string{salvageItem(1), salvageItem(2), salvageItem(3)}, 0},
		{[]string{salvageItem(1), salvageItem(2)}, 1},
		{[]string{salvageItem(1)}, 1}, // the third became undated below
		{[]string{salvageItem(1), salvageItem(2), salvageItem(3)}, 0},
		{[]string{salvageItem(1), salvageItem(2)}, 1},
		// A partial read shows that one is back, but not that others left.
		{[]string{salvageItem(1), salvageItem(3), `<item><title>A</title><title>B</title></item>`}, 0},
	} {
		feed, e := ParseFeed(salvageFeed(step.items...))
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(generation)), feed))
		catalogueCount(t, r.catalogue, "feed_absences", step.dated)
		if generation == 1 {
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM feed_absences`); return e }))
		}
	}
}

// Leaving out an entry never makes an episode look withdrawn, new episodes are
// found, and the notice goes away once the publisher has repaired the feed.
func TestDamagedFeedEntryKeepsEpisodes(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	generation := int64(0)
	accept := func(items ...string) {
		t.Helper()
		feed, e := ParseFeed(salvageFeed(items...))
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(generation), feed))
		generation++
	}
	check := func(present, absent, entries int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var p, a int
			var etag sql.NullString
			if e := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE availability='present'),(SELECT count(*) FROM episodes WHERE availability='absent'),etag FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&p, &a, &etag); e != nil {
				return e
			}
			s, e := readArchiveStatus(ctx, q, testPodcastID, time.Now(), false, verificationFreshness)
			if e != nil {
				return e
			}
			if p != present || a != absent || s.DamagedEntries != entries || s.Conflicts != entries || s.needsOwner() || entries > 0 && etag.Valid {
				t.Fatalf("present %d, absent %d, status %d of %d, validator %v", p, a, s.DamagedEntries, s.Conflicts, etag)
			}
			return nil
		}))
	}
	accept(salvageItem(1), salvageItem(2))
	check(2, 0, 0)
	accept(salvageItem(1), strings.Replace(salvageItem(2), "<title>", "<title>Bad</title><title>", 1), salvageItem(3))
	check(3, 0, 1)
	accept(salvageItem(1), strings.Replace(salvageItem(2), "<title>", "<title>Bad</title><title>", 1), salvageItem(3), salvageItem(4))
	check(4, 0, 1)
	accept(salvageItem(1), salvageItem(3), salvageItem(4))
	check(3, 1, 0)
}

// What was left out of a feed is logged with its podcast.
func TestFeedNotesNamePodcast(t *testing.T) {
	log := captureFaultLog(t)
	feed, e := parseFeedScoped(salvageFeed(salvageItem(1), `<item><title>A</title><title>B</title><guid>x</guid></item>`), nil, "https://example.invalid/feed")
	catMust(t, e)
	if log.String() != "" {
		t.Fatal("logged without the podcast", log.String())
	}
	if feed.logNotes(testPodcastID); !strings.Contains(log.String(), "damaged entries of a feed are left out") || !strings.Contains(log.String(), "podcast="+publicID(testPodcastID)) {
		t.Fatal(log.String())
	}
}
