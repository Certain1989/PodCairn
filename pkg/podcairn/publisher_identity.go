package podcairn

import (
	"context"
	"database/sql"
)

// Both checked connection and transaction implement this scoped preparation
// interface. Statements are closed before returning to their owner.
type reconciliationQuery interface {
	catalogueQuery
	PrepareContext(context.Context, string) (*sql.Stmt, error)
}

// A confirmed historical association is not a license to combine two
// simultaneous publisher items. Count all distinct current groups claiming
// each local identity before any of them may change acquisition authority.
func currentPublisherMatches(ctx context.Context, q reconciliationQuery, podcast string, groups map[string][]catalogueObservation, order []string) (map[string][]matchedEpisode, map[string]int, error) {
	matches := make(map[string][]matchedEpisode, len(order))
	claims := make(map[string]int, len(order))
	var existing bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=?)`, podcast).Scan(&existing); err != nil {
		return nil, nil, err
	}
	if !existing {
		return matches, claims, nil
	}
	statements := map[string]*sql.Stmt{}
	defer func() {
		for _, stmt := range statements {
			_ = stmt.Close()
		}
	}()
	for _, key := range order {
		kind, value := reconciliationKey(groups[key][0].ep)
		stmt := statements[kind]
		if stmt == nil {
			var err error
			stmt, err = q.PrepareContext(ctx, feedIdentitySeek(kind))
			if err != nil {
				return nil, nil, err
			}
			statements[kind] = stmt
		}
		found, err := scanFeedIdentity(stmt.QueryContext(ctx, podcast, value, kind))
		if err != nil {
			return nil, nil, err
		}
		matches[key] = found
		for _, m := range found {
			claims[m.id]++
		}
	}
	return matches, claims, nil
}

// Scan an already bounded accepted representation for this particular local
// recording. Historical links are evidence of identity only; the caller must
// still check independent current corroboration and source/revision authority.
func publisherTarget(ctx context.Context, q catalogueQuery, podcast string, m matchedEpisode, guid string, item RSSItem, links bool) (matchedEpisode, bool, error) {
	if (m.kind == "guid" && item.GUID == guid) || (m.kind == "guidless" && item.GUID == "" && item.Enclosure.URL == m.firstLocator) {
		return m, true, nil
	}
	if !links {
		return m, false, nil
	}
	kind, value := "guid", item.GUID
	if value == "" {
		kind, value = "locator", item.Enclosure.URL
	}
	var source int64
	var locator string
	err := q.QueryRowContext(ctx, `SELECT coalesce(l.source_generation,-1),coalesce(l.locator,'') FROM (SELECT 1) LEFT JOIN publisher_identity_links l ON l.podcast_id=? AND l.episode_id=? AND l.kind=? AND l.value=?`, podcast, m.id, kind, value).Scan(&source, &locator)
	if err != nil {
		return m, false, err
	}
	if source < 0 {
		return m, false, nil
	}
	m.confirmed, m.confirmedSource, m.confirmedLocator = true, source, locator
	return m, true, nil
}
func hasPublisherLinks(ctx context.Context, q catalogueQuery, podcast, episode string) (bool, error) {
	var found bool
	e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publisher_identity_links WHERE podcast_id=? AND episode_id=?)`, podcast, episode).Scan(&found)
	return found, e
}
