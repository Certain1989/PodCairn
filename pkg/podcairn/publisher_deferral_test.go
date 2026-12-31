package podcairn

import (
	"database/sql"
	"fmt"
	"testing"
)

func mergeNextSnapshot(t *testing.T, r *archiveRoots, items ...RSSItem) {
	t.Helper()
	var p feedControl
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) (e error) { p, e = loadFeedControl(t.Context(), q, testPodcastID); return e }))
	catMust(t, mergeCatalogueFeed(t.Context(), r.catalogue, testPodcastID, testCatalogueFeedScope(p.generation), feedWith(items...)))
}

func TestUndecidedEntriesDoNotHoldFeed(t *testing.T) {
	for _, different := range []bool{false, true} {
		t.Run(fmt.Sprint(different), func(t *testing.T) {
			r, items := reconciliationFixture(t, 4)
			for i := range 14 {
				feed := []RSSItem{items[3]}
				for n := range 3 {
					again := items[n]
					again.GUID = fmt.Sprint("again-", n)
					again.Enclosure.URL = fmt.Sprintf("https://example.invalid/again/%d/%d", n, i)
					if different && i > 0 {
						again.Title = fmt.Sprint("Other name ", i)
					}
					feed = append(feed, again)
				}
				feed = append(feed, sampleItem(fmt.Sprint("fresh-", i), fmt.Sprint("Fresh ", i), fmt.Sprintf("Tue, 06 Oct 2026 %02d:00:00 GMT", i), fmt.Sprint("https://example.invalid/fresh/", i)))
				mergeNextSnapshot(t, r, feed...)
				catalogueCount(t, r.catalogue, "episodes", 5+i)
				catalogueCount(t, r.catalogue, "publisher_deferrals", 3)
				catalogueCount(t, r.catalogue, "publisher_deferral_witnesses", 3*min(i+1, reconciliationWitnessLimit))
			}
			catalogueCount(t, r.catalogue, "feed_capacity_limits", 0)
			// A changing address alone doesn't take the decision away; more
			// descriptions than are kept leave the entry undecided.
			var feed []RSSItem
			for n := range 3 {
				again := items[n]
				again.GUID = fmt.Sprint("again-", n)
				again.Enclosure.URL = fmt.Sprintf("https://example.invalid/again/%d/last", n)
				feed = append(feed, again)
			}
			_, plan, _ := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/feed", feedWith(feed...))
			want := 3
			if different {
				want = 0
			}
			if plan.proposed != want || plan.ambiguous != 3-want {
				t.Fatalf("proposed %d, ambiguous %d", plan.proposed, plan.ambiguous)
			}
		})
	}
}

// Room for a contradiction is made among repeated addresses, last of all
// among those an episode has.
func TestDeferralKeepsContradiction(t *testing.T) {
	r, items := reconciliationFixture(t, 3)
	entry := func(title, address string) RSSItem {
		again := items[0]
		again.GUID, again.Title, again.Enclosure.URL = "again", title, address
		return again
	}
	for i := range 12 {
		mergeNextSnapshot(t, r, items[2], entry(items[0].Title, fmt.Sprint("https://example.invalid/again/", i)))
	}
	mergeNextSnapshot(t, r, items[2], entry(items[0].Title, items[1].Enclosure.URL))
	mergeNextSnapshot(t, r, items[2], entry("Contradiction", "https://example.invalid/again/other"))
	catalogueCount(t, r.catalogue, "publisher_deferral_witnesses", reconciliationWitnessLimit)
	var known, contradiction int
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT sum(locator=?),sum(title='Contradiction') FROM publisher_deferral_witnesses`, items[1].Enclosure.URL).Scan(&known, &contradiction)
	}))
	if known != 1 || contradiction != 1 {
		t.Fatalf("episode address %d, contradiction %d", known, contradiction)
	}
}
