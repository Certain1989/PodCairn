package podcairn

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
)

// A GUID should belong to one episode, but some publishers give it to several.
// Entries whose titles and audio addresses both differ are different episodes
// beyond doubt, so each gets an identity of its own: the GUID with a digest
// added, or the one of the archived episode that it continues. If only one of
// the two differs, it could as well be a correction. Such entries keep their
// common GUID, which holds them as a conflict.
//
// The digest is kept in the catalogue as part of the GUID and is recognized
// there later, when perhaps only one of the entries is left in the feed.
const sharedGUIDMark = "#podcairn-"

// entryAddress is the part of an audio address that names the recording.
// Values that look like signatures or access keys change without a meaning.
func entryAddress(raw string) string {
	u, e := url.Parse(raw)
	if e != nil {
		return raw
	}
	b := strings.Builder{}
	b.WriteString(noteURLKey(u))
	if !visitQueryValues(u.RawQuery, func(key, value string) bool {
		if !descriptiveSecretValue(key, value) {
			b.WriteString("\x00" + key + "\x00" + value)
		}
		return true
	}) {
		return raw
	}
	return b.String()
}

func entryTitle(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(title), " "))
}

func sharedGUID(guid, title, address string) string {
	return guid + sharedGUIDMark + catalogueDigest([]byte(guid + "\x00" + title + "\x00" + address))[:16]
}

// clearlyDifferent tells whether no title and no address belongs to more than
// one of the entries, apart from exact repetitions.
func clearlyDifferent(items []RSSItem) (entries int, ok bool) {
	titles, addresses := make(map[string]string), make(map[string]string)
	for _, item := range items {
		title, address := entryTitle(item.Title), entryAddress(item.Enclosure.URL)
		if title == "" || !validNewLocator(item.Enclosure.URL) {
			return 0, false
		}
		if known, seen := titles[title]; seen && known != address {
			return 0, false
		}
		if known, seen := addresses[address]; seen && known != title {
			return 0, false
		}
		titles[title], addresses[address] = address, title
	}
	return len(titles), true
}

// knownEntry is an episode of the archive with a shared GUID.
type knownEntry struct {
	guid              string
	addresses, titles []string
}

func (k knownEntry) has(list []string, v string) bool {
	for _, s := range list {
		if v != "" && s == v {
			return true
		}
	}
	return false
}

// separateSharedGUIDs runs before anything looks at the identities of a feed,
// under the same conditions as prepareBlankGUIDs.
func separateSharedGUIDs(ctx context.Context, c *catalogue, podcast string, feed *RSSFeed, fresh bool) error {
	groups := make(map[string][]int)
	for i := range feed.Channel.Items {
		item := &feed.Channel.Items[i]
		if item.SharedGUID != "" { // this feed was looked at before
			item.GUID, item.SharedGUID = item.SharedGUID, ""
		}
		if item.GUID != "" {
			groups[item.GUID] = append(groups[item.GUID], i)
		}
	}
	known := make(map[string][]knownEntry)
	linked := make(map[string]bool)
	if !fresh {
		if e := c.read(ctx, func(q *sql.Conn) error {
			shared, e := companionIDs(ctx, q, `SELECT DISTINCT substr(guid,1,instr(guid,?2)-1) FROM episodes WHERE podcast_id=?1 AND instr(guid,?2)>1`, podcast, sharedGUIDMark)
			if e != nil {
				return e
			}
			for _, guid := range shared {
				known[guid] = nil
			}
			for guid, items := range groups {
				if _, seen := known[guid]; len(items) < 2 && !seen {
					continue
				}
				if known[guid], e = knownEntries(ctx, q, podcast, guid); e != nil {
					return e
				}
				var link bool
				if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publisher_identity_links WHERE podcast_id=? AND kind='guid' AND value=?)`, podcast, guid).Scan(&link); e != nil {
					return e
				}
				linked[guid] = link
			}
			return nil
		}); e != nil {
			return e
		}
	}
	for guid, indexes := range groups {
		_, separated := known[guid]
		separated = separated && len(known[guid]) > 0 && (len(known[guid]) > 1 || known[guid][0].guid != guid)
		if len(indexes) < 2 && !separated || linked[guid] || len(guid) > maxLocatorBytes-len(sharedGUIDMark)-16 {
			continue
		}
		items := make([]RSSItem, 0, len(indexes))
		for _, i := range indexes {
			items = append(items, feed.Channel.Items[i])
		}
		entries, ok := clearlyDifferent(items)
		if !ok || entries < 2 && !separated {
			continue
		}
		// Two entries that continue the same episode are not that different.
		chosen, taken := make([]string, len(items)), make(map[string]string)
		for n, item := range items {
			title := entryTitle(item.Title)
			chosen[n] = chooseIdentity(known[guid], guid, title, entryAddress(item.Enclosure.URL))
			if other, seen := taken[chosen[n]]; seen && other != title {
				ok = false
			}
			taken[chosen[n]] = title
		}
		if !ok {
			continue
		}
		for n, i := range indexes {
			if item := &feed.Channel.Items[i]; chosen[n] != guid {
				item.SharedGUID, item.GUID = guid, chosen[n]
			}
		}
	}
	return nil
}

// The recording says more than a title, which can be corrected.
func chooseIdentity(known []knownEntry, guid, title, address string) string {
	for _, k := range known {
		if k.has(k.addresses, address) {
			return k.guid
		}
	}
	for _, k := range known {
		if k.has(k.titles, title) {
			return k.guid
		}
	}
	return sharedGUID(guid, title, address)
}

func knownEntries(ctx context.Context, q catalogueQuery, podcast, guid string) ([]knownEntry, error) {
	rows, e := q.QueryContext(ctx, `SELECT guid,coalesce(exact_locator,''),coalesce(current_locator,''),first_title,title FROM episodes WHERE podcast_id=?1 AND (guid=?2 OR guid>=?2||?3 AND guid<?2||?3||'g') ORDER BY ordinal`, podcast, guid, sharedGUIDMark)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var found []knownEntry
	for rows.Next() {
		var k knownEntry
		var first, current, firstTitle, title string
		if e = rows.Scan(&k.guid, &first, &current, &firstTitle, &title); e != nil {
			return nil, e
		}
		k.addresses = []string{entryAddress(first), entryAddress(current)}
		k.titles = []string{entryTitle(firstTitle), entryTitle(title)}
		found = append(found, k)
	}
	return found, rows.Err()
}

// clearSharedConflict removes the evidence of a conflict about a GUID whose
// entries have identities of their own now.
func clearSharedConflict(ctx context.Context, tx feedMutationQuery, podcast, guid string) error {
	if _, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind IN ('conflict','unresolved') AND identity_guid=?`, podcast, guid); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `DELETE FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?`, podcast, compactIdentity(guid, "", false))
	return e
}
