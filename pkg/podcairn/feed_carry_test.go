package podcairn

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func carryItem(n int, extra string) string {
	return fmt.Sprintf(`<item><title>Episode %[1]d</title><guid>episode-%[1]d</guid><pubDate>Mon, 0%[1]d Jan 2024 00:00:00 GMT</pubDate><description>Notes %[1]d</description><content:encoded>&lt;p&gt;Text %[1]d &lt;img src="https://example.invalid/note-%[1]d"&gt;&lt;/p&gt;</content:encoded><enclosure url="https://example.invalid/%[1]d.mp3" length="1" type="audio/mpeg"/>`+
		`<itunes:image href="https://example.invalid/art-%[1]d"/><podcast:person img="https://example.invalid/person">Person</podcast:person><podcast:image href="https://example.invalid/wide-%[1]d"/>`+
		`<podcast:transcript url="https://example.invalid/transcript-%[1]d.txt" type="text/plain" rel="captions"/><podcast:chapters url="https://example.invalid/chapters-%[1]d.json" type="application/json+chapters"/>`+
		`<psc:chapters version="1.2"><psc:chapter start="00:00:00" title="Inline" image="https://example.invalid/inline-%[1]d"/></psc:chapters>%[2]s</item>`, n, extra)
}

func carryFeed(t *testing.T, title string, items ...string) *RSSFeed {
	t.Helper()
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:psc="http://podlove.org/simple-chapters"><channel><title>` + title + `</title><itunes:image href="https://example.invalid/show"/>` + strings.Join(items, "") + `</channel></rss>`))
	catMust(t, e)
	return f
}

// Carrying unchanged items over must leave exactly the rows that recording
// them again leaves.
func TestCarriedItemsEqualRecorded(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, "")
	version := "1"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, ".json"):
			return syntheticResponse(req, []byte(versionChapters(version)("/"+req.URL.Path)), "application/json+chapters"), nil
		case strings.HasSuffix(req.URL.Path, ".txt"):
			return syntheticResponse(req, []byte("Transcript "+version), "text/plain"), nil
		}
		return syntheticResponse(req, []byte(versionPicture(version)), "image/png"), nil
	})
	fetch := func(turns int) {
		for range turns {
			done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
			catMust(t, e)
			if done {
				return
			}
		}
	}
	accept := func(feed *RSSFeed) {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), feed))
	}
	dump := func() string {
		t.Helper()
		var out bytes.Buffer
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			_, e := exportLogicalRows(ctx, q, &out, catalogueLogicalTables(catalogueVersion))
			return e
		}))
		return out.String()
	}
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	file := filepath.Join(config, catalogueName)
	reopen := func(closed func()) {
		t.Helper()
		catMust(t, r.Close())
		closed()
		r, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
	}
	defer func() { r.Close() }()
	items := []string{carryItem(1, ""), carryItem(2, ""), carryItem(3, ""), carryItem(4, ""), carryItem(4, "<comments>https://example.invalid/other</comments>")}
	accept(carryFeed(t, "Example", items...))
	fetch(100)
	// One picture, chapter file and transcript after another gets a new version
	// while the feed stays the same or changes elsewhere.
	for step, change := range []func(){
		func() {},
		func() {
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
				return e
			}))
			version = "2"
			fetch(9)
		},
		func() { fetch(100) },
		func() { items[1] = strings.Replace(items[1], `length="1"`, `length="2"`, 1) },
		func() { items = items[1:] },
		func() {
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
				return e
			}))
			version = "3"
			fetch(20)
		},
		func() {},
	} {
		change()
		feed := carryFeed(t, fmt.Sprint("Example ", step), items...)
		var states [2]string
		var before []byte
		for i, carried := range []bool{step%2 == 0, step%2 != 0} {
			reopen(func() {
				if i == 0 {
					before = mustReadForward(t, file)
				} else {
					catMust(t, os.WriteFile(file, before, 0600))
				}
			})
			if carried {
				r.catalogue.recordedFeeds.Store(testPodcastID, int64(0))
			}
			accept(feed)
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE podcasts SET last_changed_at=0; UPDATE feed_absences SET noticed_at=0; UPDATE unused_locators SET seen=0,replaced=replaced*0`)
				return e
			}))
			states[i] = dump()
			catMust(t, r.catalogue.fullIntegrity(ctx))
		}
		if states[0] != states[1] {
			a, b := strings.Split(states[0], "\n"), strings.Split(states[1], "\n")
			for i := range min(len(a), len(b)) {
				if a[i] != b[i] {
					t.Errorf("step %d, %d carried\n%.600s\n%.600s", step, step%2, a[i], b[i])
				}
			}
			t.FailNow()
		}
	}
	// The comparison is only worth something if items really were carried over:
	// recording an item again would restore this value.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_declarations SET hint='untouched' WHERE kind='transcript'`)
		return e
	}))
	accept(carryFeed(t, "Example changed", items...))
	catalogueCount(t, r.catalogue, "companion_declarations WHERE hint='untouched' AND generation=(SELECT generation FROM podcasts)", 2)
}
