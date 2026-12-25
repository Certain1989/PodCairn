package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// itemFacts is what a feed item declares besides its descriptive texts. The
// feed itself is kept only in its latest version, so this is recorded per
// episode and stays when the episode leaves the feed.
type itemFacts struct{ enclosureType, permalink string }

const maxEnclosureType = 255

// permalinkAbsent: the feed does not say whether the ID is an address. The
// attribute then counts as true, but that is a rule, not what was published.
const permalinkAbsent = "absent"

func declaredPermalink(value string) string {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case "true", "false":
		return v
	}
	return permalinkAbsent
}

func declaredFacts(item RSSItem) itemFacts {
	v := itemFacts{strings.TrimSpace(item.Enclosure.Type), item.guidPermalink}
	if len(v.enclosureType) > maxEnclosureType || !utf8.ValidString(v.enclosureType) || strings.ContainsRune(v.enclosureType, 0) {
		v.enclosureType = ""
	}
	return v
}

// feedFacts writes only what differs from what is recorded already.
type feedFacts struct{ known map[string]itemFacts }

func loadFeedFacts(ctx context.Context, q catalogueQuery, podcast string) (feedFacts, error) {
	v := feedFacts{map[string]itemFacts{}}
	rows, e := q.QueryContext(ctx, `SELECT f.episode_id,coalesce(f.enclosure_type,''),coalesce(f.guid_permalink,'') FROM episodes e CROSS JOIN publisher_item_facts f ON f.episode_id=e.episode_id WHERE e.podcast_id=?`, podcast)
	if e != nil {
		return v, e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var f itemFacts
		if e = rows.Scan(&id, &f.enclosureType, &f.permalink); e != nil {
			return v, e
		}
		v.known[id] = f
	}
	return v, rows.Err()
}

func (v feedFacts) record(ctx context.Context, tx feedMutationQuery, episode string, f itemFacts) error {
	old, ok := v.known[episode]
	if f.permalink == "" {
		f.permalink = old.permalink // from the stored feed, which lacks it
	}
	if ok && old == f {
		return nil
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO publisher_item_facts(episode_id,enclosure_type,guid_permalink) VALUES(?,nullif(?,''),nullif(?,'')) ON CONFLICT(episode_id) DO UPDATE SET enclosure_type=excluded.enclosure_type,guid_permalink=excluded.guid_permalink`, episode, f.enclosureType, f.permalink)
	v.known[episode] = f
	return e
}

// feedFactsMissing says that a feed was accepted before these facts were kept.
// It is then read in full once after a start, even if it has not changed.
func feedFactsMissing(ctx context.Context, q catalogueQuery, podcast string) (missing bool, e error) {
	e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e LEFT JOIN publisher_item_facts f ON f.episode_id=e.episode_id WHERE e.podcast_id=? AND e.availability='present' AND f.guid_permalink IS NULL)`, podcast).Scan(&missing)
	return missing, e
}

// fillFeedFacts takes the declared audio types from the stored feed, which
// needs no answer from the publisher: the subscription may have ended.
func fillFeedFacts(ctx context.Context, c *catalogue, podcast string) error {
	var missing bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=? AND e.availability='present' AND NOT EXISTS(SELECT 1 FROM publisher_item_facts f WHERE f.episode_id=e.episode_id))`, podcast).Scan(&missing)
	}); e != nil || !missing {
		return e
	}
	items, e := loadAcceptedItems(ctx, c, podcast)
	if e != nil {
		return e
	}
	if len(items) == 0 {
		return nil
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		facts, e := loadFeedFacts(ctx, tx, podcast)
		if e != nil {
			return e
		}
		writes := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer writes.close()
		episodes, e := listedEpisodes(ctx, tx, podcast)
		if e != nil {
			return e
		}
		for _, item := range items {
			id := episodes[item.key]
			if _, ok := facts.known[id]; ok || id == "" {
				continue
			}
			if e = facts.record(ctx, writes, id, itemFacts{enclosureType: item.enclosureType}); e != nil {
				return e
			}
		}
		return nil
	})
}

// acceptedItem is one entry of the stored feed. Its key names the episode it
// belongs to: the ID, or the address of the audio if there is none.
type acceptedItem struct {
	key           [2]string
	audio         bool
	enclosureType string
}

// loadAcceptedItems reads the stored feed in pages.
func loadAcceptedItems(ctx context.Context, c *catalogue, podcast string) (items []acceptedItem, e error) {
	var generation int64
	for last, more := int64(-1), true; more; {
		if e = c.read(ctx, func(q *sql.Conn) error {
			var now int64
			if e := q.QueryRowContext(ctx, `SELECT coalesce(accepted_generation,-1) FROM podcasts WHERE podcast_id=?`, podcast).Scan(&now); e != nil {
				return e
			}
			if last >= 0 && now != generation {
				return errManagementChanged
			}
			generation, more = now, false
			rows, e := q.QueryContext(ctx, `SELECT item_ordinal,raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal>? ORDER BY item_ordinal LIMIT 500`, podcast, last)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var raw sql.RawBytes
				if e = rows.Scan(&last, &raw); e != nil {
					return e
				}
				var item RSSItem
				if json.Unmarshal(raw, &item) != nil {
					return errCatalogue
				}
				v := acceptedItem{key: [2]string{item.GUID, ""}, audio: item.Enclosure.URL != "", enclosureType: declaredFacts(item).enclosureType}
				if item.GUID == "" {
					v.key[1] = item.Enclosure.URL
				}
				items = append(items, v)
				more = true
			}
			return rows.Err()
		}); e != nil {
			return nil, e
		}
	}
	return items, nil
}

// listedEpisodes are the episodes that the feed lists, by the key of the entry.
func listedEpisodes(ctx context.Context, q catalogueQuery, podcast string) (map[[2]string]string, error) {
	rows, e := q.QueryContext(ctx, `SELECT episode_id,coalesce(guid,''),coalesce(current_locator,''),coalesce(exact_locator,'') FROM episodes WHERE podcast_id=? AND availability='present'`, podcast)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	episodes := map[[2]string]string{}
	for rows.Next() {
		var id, guid, current, first string
		if e = rows.Scan(&id, &guid, &current, &first); e != nil {
			return nil, e
		}
		if guid != "" {
			episodes[[2]string{guid, ""}] = id
			continue
		}
		episodes[[2]string{"", first}] = id
		episodes[[2]string{"", current}] = id
	}
	return episodes, rows.Err()
}
