package podcairn

import (
	"context"
	"database/sql"
	"strings"
)

// prepareFeedIdentities settles what identifies each entry of a feed.
func prepareFeedIdentities(ctx context.Context, c *catalogue, podcast string, feed *RSSFeed, fresh bool) (fault error) {
	defer contained("feed entries", errXMLBounds, &fault)
	checking("feed entries")
	if e := prepareBlankGUIDs(ctx, c, podcast, feed, fresh); e != nil {
		return e
	}
	return separateSharedGUIDs(ctx, c, podcast, feed, fresh)
}

// Blank declarations are not publisher identities. Preserve their exact raw
// value in accepted items, while using the existing GUID-less rule for a new
// item. A previously allocated literal blank GUID is immutable; its original
// identity semantics continue to apply. Do not reinterpret unresolved GUID
// evidence or manufacture a new locator identity from a known ambiguous URL.
// The caller serializes the podcast and rechecks its source/generation before
// committing. All lookups are scoped exact keys in the existing indexes.
func prepareBlankGUIDs(ctx context.Context, c *catalogue, podcast string, feed *RSSFeed, fresh bool) error {
	if feed == nil {
		return errXMLBounds
	}
	if len(feed.Channel.Items) > feed.feedLimits().FeedItems {
		return errFeedCapacity
	}
	var blanks []int
	for i, item := range feed.Channel.Items {
		if item.RawBlankGUID != "" {
			if item.GUID != "" || strings.TrimSpace(item.RawBlankGUID) != "" || len(item.RawBlankGUID) > maxLocatorBytes {
				return errXMLBounds
			}
			blanks = append(blanks, i)
		} else if item.GUID != "" && strings.TrimSpace(item.GUID) == "" {
			if len(item.GUID) > maxLocatorBytes {
				return errXMLBounds
			}
			blanks = append(blanks, i)
		}
	}
	if len(blanks) == 0 {
		return nil
	}
	apply := func(q catalogueQuery) error {
		known := make(map[string]bool)
		for _, i := range blanks {
			item := &feed.Channel.Items[i]
			raw := item.GUID
			if item.RawBlankGUID != "" {
				raw = item.RawBlankGUID
			}
			legacy, ok := known[raw]
			if !ok && q != nil {
				var unresolved bool
				e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND guid=?), EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND identity_guid=?) OR EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?)`, podcast, raw, podcast, raw, podcast, compactIdentity(raw, "", false)).Scan(&legacy, &unresolved)
				if e != nil {
					return e
				}
				if unresolved && !legacy {
					return errAmbiguousIdentity
				}
				known[raw] = legacy
			}
			if legacy {
				item.GUID, item.RawBlankGUID = raw, ""
				continue
			}
			item.GUID, item.RawBlankGUID = "", raw
		}
		// A GUID and an unusable blank declaration for the same URL are not
		// permission to coalesce or allocate a second episode. The existing
		// GUID-less identity rules still apply to truly new locators.
		guidLocators := make(map[string]bool)
		for _, item := range feed.Channel.Items {
			if item.GUID != "" && item.Enclosure.URL != "" {
				guidLocators[item.Enclosure.URL] = true
			}
		}
		var restricted, restrictionChecked bool
		for _, i := range blanks {
			item := feed.Channel.Items[i]
			loc := item.Enclosure.URL
			if item.RawBlankGUID == "" || loc == "" {
				continue
			}
			if guidLocators[loc] {
				return errAmbiguousIdentity
			}
			if q == nil {
				continue
			}
			var guid, guidless, retained bool
			e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND identity_kind='guid' AND exact_locator=?) OR EXISTS(SELECT 1 FROM publisher_identity_links WHERE podcast_id=? AND kind='guid' AND locator=?) OR EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND identity_locator=? AND identity_guid IS NOT NULL), EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND identity_kind='guidless' AND exact_locator=?) OR EXISTS(SELECT 1 FROM publisher_identity_links WHERE podcast_id=? AND kind='locator' AND value=?) OR EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND identity_locator=? AND identity_guid IS NULL) OR EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?), EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, podcast, loc, podcast, loc, podcast, loc, podcast, loc, podcast, loc, podcast, loc, podcast, compactIdentity("", loc, true), podcast, loc).Scan(&guid, &guidless, &retained)
			if e != nil {
				return e
			}
			// A retained locator with no scoped GUID-less witness might be a
			// rotated historical GUID locator. Do not guess its role.
			if !guidless && !restrictionChecked {
				restricted, e = contextRestricted(ctx, q, podcast)
				if e != nil {
					return e
				}
				restrictionChecked = true
			}
			if guid || !guidless && (retained || restricted) {
				return errAmbiguousIdentity
			}
		}
		return nil
	}
	if fresh {
		return apply(nil)
	}
	return c.read(ctx, func(q *sql.Conn) error { return apply(q) })
}
