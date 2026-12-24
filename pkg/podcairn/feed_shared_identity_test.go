package podcairn

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

type sharedEntry struct{ title, address string }

func sharedFeed(t *testing.T, entries ...sharedEntry) *RSSFeed {
	t.Helper()
	var b strings.Builder
	b.WriteString(`<rss><channel><title>Example</title>`)
	for _, v := range entries {
		day := strings.Index("FST", v.title[:min(1, len(v.title))]) + 1 // the same for the same episode
		fmt.Fprintf(&b, `<item><title>%s</title><guid>same</guid><pubDate>Mon, 0%d Jan 2024 00:00:00 GMT</pubDate><enclosure url="https://media.invalid/%s" length="1" type="audio/mpeg"/></item>`, v.title, max(day, 1), v.address)
	}
	b.WriteString(`</channel></rss>`)
	f, e := ParseFeed([]byte(b.String()))
	catMust(t, e)
	return f
}

func TestSharedGUIDs(t *testing.T) {
	first, second, third := sharedEntry{"First", "1.mp3?token=Aa1Bb2Cc3Dd4Ee5Ff6"}, sharedEntry{"Second", "2.mp3?token=Aa1Bb2Cc3Dd4Ee5Ff6"}, sharedEntry{"Third", "3.mp3"}
	for _, v := range []struct {
		name  string
		feeds [][]sharedEntry
		// Titles of the episodes afterwards, and whether a conflict is left.
		episodes string
		conflict bool
	}{
		{"together", [][]sharedEntry{{first, second}}, "First,Second", false},
		{"three", [][]sharedEntry{{first, second, third}}, "First,Second,Third", false},
		{"later", [][]sharedEntry{{first}, {second, first}}, "First,Second", false},
		{"only one left", [][]sharedEntry{{first}, {first, second}, {second}, {first}, {second, third}}, "First,Second,Third", false},
		{"all new, one after another", [][]sharedEntry{{first, second}, {third}, {second}}, "First,Second,Third", false},
		{"signed again", [][]sharedEntry{{first, second}, {{"First", "1.mp3?token=Gg7Hh8Ii9Jj0Kk1Ll2"}, {"Second", "2.mp3?token=Gg7Hh8Ii9Jj0Kk1Ll2"}}}, "First,Second", false},
		{"title corrected", [][]sharedEntry{{first, second}, {{"First, corrected", first.address}, second}}, "First, corrected,Second", false},
		{"moved", [][]sharedEntry{{first, second}, {{"First", "moved/1.mp3"}, second}}, "First,Second", false},
		{"named by the query", [][]sharedEntry{{{"First", "get?id=1"}, {"Second", "get?id=2"}}}, "First,Second", false},
		{"repeated", [][]sharedEntry{{first, first, second}}, "First,Second", false},
		{"same address", [][]sharedEntry{{first, {"Other", first.address}}}, "", true},
		{"same title", [][]sharedEntry{{first, {"First", "2.mp3"}}}, "", true},
		{"signed differently", [][]sharedEntry{{first, {"Other", "1.mp3?token=Gg7Hh8Ii9Jj0Kk1Ll2"}}}, "", true},
		{"no title", [][]sharedEntry{{first, {"", "2.mp3"}}}, "", true},
		{"one of three unclear", [][]sharedEntry{{first, second, {"Second", "3.mp3"}}}, "", true},
		{"clear later", [][]sharedEntry{{first, {"Other", first.address}}, {first, second}}, "First,Second", false},
	} {
		t.Run(v.name, func(t *testing.T) {
			ctx := t.Context()
			r, _ := companionPendingFixture(t, "")
			for _, entries := range v.feeds {
				m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), sharedFeed(t, entries...)))
				catMust(t, r.catalogue.fullIntegrity(ctx))
				// Reading the same feed again must change nothing.
				m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), sharedFeed(t, entries...)))
				again, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				if again.Generation != m.Generation {
					t.Error("the same feed was accepted twice")
				}
			}
			var titles []string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var e error
				titles, e = companionIDs(ctx, q, `SELECT title FROM episodes WHERE (guid='same' OR guid LIKE 'same#podcairn-%') AND phase='pending' ORDER BY title`)
				return e
			}))
			if got := strings.Join(titles, ","); got != v.episodes {
				t.Errorf("episodes %q, want %q", got, v.episodes)
			}
			catalogueCount(t, r.catalogue, "episodes WHERE guid LIKE 'same%'", strings.Count(v.episodes, "First")+strings.Count(v.episodes, "Second")+strings.Count(v.episodes, "Third"))
			var conflict bool
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE kind IN ('conflict','unresolved'))`).Scan(&conflict)
			}))
			if conflict != v.conflict {
				t.Errorf("conflict %v, want %v", conflict, v.conflict)
			}
		})
	}
}
