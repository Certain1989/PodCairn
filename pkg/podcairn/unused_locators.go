package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Some publishers sign the address of every episode anew each time the feed is
// read. Every address ever seen is private and is compared with all texts that
// leave PodCairn, so such a feed adds thousands of values a day, and everything
// that reads them gets slower without end.
//
// An address can be forgotten if it never mattered: only the enclosure of a
// feed item named it, PodCairn never sent a request to it, the feed has named
// another one for two days, and nothing that is stored for the podcast contains
// a private part of it that no other address keeps private. Whatever cannot be
// proven keeps the address for good.
const (
	unusedLocatorRest  = 48 * time.Hour
	unusedLocatorBatch = 6 * time.Hour // look through the podcast this often at most
	unusedLocatorCount = 20000         // forgotten in one go
)

// audioLocators are the audio addresses of a feed, and those of them that were
// never seen before.
type audioLocators struct{ all, fresh string }

func newAudioLocators(ctx context.Context, tx *sql.Tx, podcast string, feed *RSSFeed, privacy *feedReferenceEvidence) (v audioLocators, e error) {
	named := make(map[string]bool)
	for _, item := range feed.Channel.Items {
		if kind, ok := privacy.refs[item.Enclosure.URL]; ok && kind&(feedGUID|feedAddress) == 0 {
			named[item.Enclosure.URL] = true
		}
	}
	all := make([]string, 0, len(named))
	for u := range named {
		all = append(all, u)
	}
	slices.Sort(all)
	list, e := json.Marshal(all)
	if e != nil {
		return v, e
	}
	fresh, e := companionIDs(ctx, tx, `SELECT u.value FROM json_each(?2) u WHERE NOT EXISTS(SELECT 1 FROM private_locators l WHERE l.podcast_id=?1 AND l.value=u.value)`, podcast, string(list))
	if e != nil {
		return v, e
	}
	added, e := json.Marshal(fresh)
	return audioLocators{string(list), string(added)}, e
}

// record keeps the evidence up to date in the transaction that accepts a feed.
// A feed that could not be read completely does not show what was replaced.
func (v audioLocators) record(ctx context.Context, tx *sql.Tx, podcast string, partial bool, now time.Time) error {
	at := now.UnixMilli()
	// CROSS JOIN reads the list once; the other order reads it for every address.
	if _, e := tx.ExecContext(ctx, `INSERT INTO unused_locators(podcast_id,value,seen) SELECT l.podcast_id,l.value,?3 FROM json_each(?2) u CROSS JOIN private_locators l ON l.podcast_id=?1 AND l.value=u.value WHERE l.role='locator'`, podcast, v.fresh, at); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `UPDATE unused_locators SET replaced=NULL WHERE podcast_id=?1 AND replaced IS NOT NULL AND value IN (SELECT value FROM json_each(?2))`, podcast, v.all); e != nil {
		return e
	}
	if partial {
		return nil
	}
	_, e := tx.ExecContext(ctx, `UPDATE unused_locators SET replaced=?3 WHERE podcast_id=?1 AND replaced IS NULL AND value NOT IN (SELECT value FROM json_each(?2))`, podcast, v.all, at)
	return e
}

// locatorUsed keeps an address for good, before it is used for a request.
func locatorUsed(ctx context.Context, tx *sql.Tx, podcast, locator string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM unused_locators WHERE podcast_id=? AND value=?`, podcast, locator)
	return e
}

// While something is unfinished, or an episode is withheld because of a private
// value in it, nothing is forgotten: the reason must not disappear unnoticed.
const mayForgetLocatorsSQL = `SELECT NOT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=p.podcast_id)
 AND NOT EXISTS(SELECT 1 FROM companion_file_intents i WHERE i.podcast_id=p.podcast_id)
 AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)
 AND NOT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.error_code IN ('media-or-name-unqualified','unqualified-media-metadata','unqualified-media-disclosure'))
 AND NOT EXISTS(SELECT 1 FROM protected_originals o JOIN episodes e ON e.episode_id=o.episode_id WHERE e.podcast_id=p.podcast_id AND o.reason IN ('unqualified-media-metadata','unqualified-media-disclosure'))
 AND p.held_reason IS NULL,p.source_generation,p.generation FROM podcasts p WHERE p.podcast_id=?`

type unusedLocators struct {
	due    map[string]bool     // address: no need for it found so far
	owners map[string][]string // private value: addresses that have it
	kept   []string
	seen   time.Time // the first of them
}

// keep makes sure that a stored value stays private. One of the addresses that
// have it is enough for that: a publisher may put the same new token into the
// addresses of all episodes, and an episode that is new at that time stores one.
func (v *unusedLocators) keep(value string) bool {
	owners := v.owners[value]
	if len(owners) > 0 && !slices.ContainsFunc(owners, func(u string) bool { return !v.due[u] }) {
		delete(v.due, owners[0])
		v.kept = append(v.kept, owners[0])
	}
	return len(v.due) == 0
}

func forgetUnusedLocators(ctx context.Context, r *archiveRoots, podcast string, now time.Time) error {
	c := r.catalogue
	cutoff := now.Add(-unusedLocatorRest).UnixMilli()
	due := func() (found bool, e error) {
		e = c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unused_locators WHERE podcast_id=? AND replaced<=?)`, podcast, now.Add(-unusedLocatorRest-unusedLocatorBatch).UnixMilli()).Scan(&found)
		})
		return found, e
	}
	if found, e := due(); e != nil || !found {
		return e
	}
	if last, ok := r.locatorsSearched.Load(podcast); ok && now.Sub(last.(time.Time)).Abs() < unusedLocatorBatch {
		return nil // a file couldn't be read then
	}
	// Nothing may be stored for the podcast while it is being looked through.
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return nil // at the next check
	}
	defer unlock()
	var allowed bool
	var source, generation int64
	v := unusedLocators{due: make(map[string]bool), owners: make(map[string][]string)}
	meta, e := loadCatalogueMeta(ctx, c, podcast)
	if e != nil {
		return e
	}
	e = c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, mayForgetLocatorsSQL, podcast).Scan(&allowed, &source, &generation); e != nil || !allowed {
			return e
		}
		restricted, e := contextRestricted(ctx, q, podcast)
		if allowed = !restricted; e != nil || restricted {
			return e
		}
		rows, e := q.QueryContext(ctx, `SELECT u.value,u.seen FROM unused_locators u JOIN private_locators l ON l.podcast_id=u.podcast_id AND l.value=u.value WHERE u.podcast_id=? AND u.replaced<=? AND l.role='locator' ORDER BY u.replaced LIMIT ?`, podcast, cutoff, unusedLocatorCount)
		if e != nil {
			return e
		}
		defer rows.Close()
		first := now.UnixMilli()
		for rows.Next() {
			var u string
			var seen int64
			if e = rows.Scan(&u, &seen); e != nil {
				return e
			}
			v.due[u] = true
			first = min(first, seen)
		}
		v.seen = time.UnixMilli(first)
		return rows.Err()
	})
	if e != nil || !allowed || len(v.due) == 0 {
		return e
	}
	if e = v.collect(ctx, c, podcast, &meta); e != nil {
		return e
	}
	values := make([]string, 0, len(v.owners))
	for s := range v.owners {
		values = append(values, s)
	}
	matcher := &secretMatcher{secrets: values}
	if e = v.searchCatalogue(ctx, c, podcast, matcher); e != nil {
		return e
	}
	if e = v.searchFiles(ctx, r, podcast, matcher, now); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A file that is missing or can't be read may contain anything, so the
		// addresses stay. Don't look through the podcast again at every check.
		r.locatorsSearched.Store(podcast, now)
		return nil
	}
	r.locatorsSearched.Delete(podcast)
	gone := make([]string, 0, len(v.due))
	for u := range v.due {
		gone = append(gone, u)
	}
	forget, e := json.Marshal(gone)
	if e != nil {
		return e
	}
	keep, e := json.Marshal(v.kept)
	if e != nil {
		return e
	}
	var count int64
	e = c.write(ctx, func(tx *sql.Tx) error {
		var still bool
		var s, g int64
		if e := tx.QueryRowContext(ctx, mayForgetLocatorsSQL, podcast).Scan(&still, &s, &g); e != nil {
			return e
		}
		if !still || s != source || g != generation {
			return errAcquisitionHeld
		}
		result, e := tx.ExecContext(ctx, `DELETE FROM private_locators WHERE podcast_id=?1 AND role='locator' AND value IN (SELECT value FROM json_each(?2)) AND EXISTS(SELECT 1 FROM unused_locators u WHERE u.podcast_id=?1 AND u.value=private_locators.value AND u.replaced<=?3)`, podcast, string(forget), cutoff)
		if e != nil {
			return e
		}
		if count, e = result.RowsAffected(); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `DELETE FROM unused_locators WHERE podcast_id=?1 AND value IN (SELECT value FROM json_each(?2))`, podcast, string(keep))
		return e
	})
	if errors.Is(e, errAcquisitionHeld) {
		return nil
	}
	if e == nil && count > 0 {
		slog.Info("replaced audio addresses that were never used are forgotten", "podcast", publicID(podcast), "addresses", count)
	}
	return e
}

// collect finds the values that nobody would protect any more without the due
// addresses. What a remaining address contains as well stays private anyway.
func (v *unusedLocators) collect(ctx context.Context, c *catalogue, podcast string, meta *PodcastMeta) error {
	visit := func(raw string, kind locatorEvidence, found func(string)) bool {
		add := func(s string) bool {
			return visitMetadataSecretForms(s, func(form string) bool { found(form); return true })
		}
		return collectMetadataLocator(meta, raw, kind, add, add)
	}
	for u := range v.due {
		if !visit(u, evidenceLocator, func(s string) {
			if o := v.owners[s]; len(o) == 0 || o[len(o)-1] != u {
				v.owners[s] = append(o, u)
			}
		}) {
			// Not readable as an address, so its parts are unknown.
			delete(v.due, u)
			v.kept = append(v.kept, u)
		}
	}
	protected := func(s string) { delete(v.owners, s) }
	visit(meta.FeedURL, evidenceFeed, protected)
	visit(meta.ImageURL, evidenceLocator, protected)
	const pageSize = 512
	for after := ""; ; {
		var page []nativeLocatorEvidence
		if e := c.read(ctx, func(q *sql.Conn) error {
			var e error
			page, e = nativeEvidencePage(ctx, q, podcast, after, false, pageSize)
			return e
		}); e != nil {
			return e
		}
		for _, l := range page {
			after = l.value
			if !v.due[l.value] {
				visit(l.value, l.kind, protected)
			}
		}
		if len(page) < pageSize {
			return nil
		}
	}
}

// storedTextForms gives the ways in which a stored text can hold a value: as it
// is, inside JSON or markup, and percent-encoded.
func storedTextForms(s string) []string {
	s = strings.ToLower(s)
	forms := []string{s}
	add := func(next string) {
		if next != s {
			forms = append(forms, next)
			s = next
		}
	}
	add(jsonEscapes.Replace(s))
	add(html.UnescapeString(s))
	for range 2 {
		add(unescapePercent(s))
	}
	return forms
}

var jsonEscapes = strings.NewReplacer(`\\u0026`, "&", `\\u003c`, "<", `\\u003e`, ">", `\u0026`, "&", `\u003c`, "<", `\u003e`, ">", `\/`, "/")

// unescapePercent decodes what it can. A single stray percent sign must not
// hide the rest of a long text.
func unescapePercent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	digit := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c >= 'a' && c <= 'f':
			return c - 'a' + 10, true
		case c >= 'A' && c <= 'F':
			return c - 'A' + 10, true
		}
		return 0, false
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			high, ok := digit(s[i+1])
			low, too := digit(s[i+2])
			if ok && too {
				b.WriteByte(high<<4 | low)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return strings.ToLower(b.String())
}

func (v *unusedLocators) search(ctx context.Context, matcher *secretMatcher, s string) error {
	for _, form := range storedTextForms(s) {
		if matcher.find(ctx, form, v.keep) {
			break
		}
	}
	return ctx.Err()
}

// Tables without a podcast: settings, accounts and labels of the operator, and
// a detail of unfinished work, during which nothing is forgotten.
var unscopedTables = []string{"archive", "trusted_network_rules", "folder_aliases", "staging_holds", "rss_global", "repair_alternate_sources", "admin_labels", "catalogue_backup_policy", "notification_settings", "companion_version_policy"}

// podcastRowsSQL selects the rows of a table that belong to podcast ?1, or
// gives nothing for a table that is not divided by podcast.
func podcastRowsSQL(columns []string) string {
	for _, key := range [][2]string{{"podcast_id", ""}, {"episode_id", "episodes"}, {"asset_id", "companion_assets"}, {"declaration_id", "companion_declarations"}} {
		if !slices.Contains(columns, key[0]) {
			continue
		}
		if key[1] == "" {
			return "podcast_id=?1"
		}
		return key[0] + " IN (SELECT " + key[0] + " FROM " + key[1] + " WHERE podcast_id=?1)"
	}
	return ""
}

// searchCatalogue looks through every text of the podcast in every table, so
// that a column added later cannot be overlooked.
func (v *unusedLocators) searchCatalogue(ctx context.Context, c *catalogue, podcast string, matcher *secretMatcher) error {
	type source struct {
		name, texts, scope string
		rowid              bool
	}
	var tables []source
	if e := c.read(ctx, func(q *sql.Conn) error {
		names, e := companionIDs(ctx, q, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND substr(name,1,7)!='sqlite_' AND name NOT IN ('private_locators','unused_locators') ORDER BY name`)
		if e != nil {
			return e
		}
		for _, name := range names {
			columns, e := companionIDs(ctx, q, `SELECT name FROM pragma_table_info(?)`, name)
			if e != nil {
				return e
			}
			texts, e := companionIDs(ctx, q, `SELECT '"'||name||'"' FROM pragma_table_info(?) WHERE type IN ('TEXT','BLOB','ANY')`, name)
			if e != nil {
				return e
			}
			t := source{name: name, texts: strings.Join(texts, ","), scope: podcastRowsSQL(columns)}
			if t.scope == "" {
				if !slices.Contains(unscopedTables, name) {
					return errCatalogue
				}
				continue
			}
			if e = q.QueryRowContext(ctx, `SELECT wr=0 FROM pragma_table_list WHERE schema='main' AND name=?`, name).Scan(&t.rowid); e != nil {
				return e
			}
			if len(texts) > 0 {
				tables = append(tables, t)
			}
		}
		return nil
	}); e != nil {
		return e
	}
	for _, t := range tables {
		scan := func(where string, args ...any) error {
			var texts []string
			if e := c.read(ctx, func(q *sql.Conn) error {
				rows, e := q.QueryContext(ctx, `SELECT `+t.texts+` FROM "`+t.name+`" WHERE `+where, args...)
				if e != nil {
					return e
				}
				defer rows.Close()
				raw := make([]sql.RawBytes, strings.Count(t.texts, ",")+1)
				into := make([]any, len(raw))
				for i := range raw {
					into[i] = &raw[i]
				}
				for rows.Next() {
					if e = rows.Scan(into...); e != nil {
						return e
					}
					for _, b := range raw {
						if len(b) >= 4 {
							texts = append(texts, string(b))
						}
					}
				}
				return rows.Err()
			}); e != nil {
				return e
			}
			// The catalogue is free for others while the texts are compared.
			return v.search(ctx, matcher, strings.Join(texts, "\n"))
		}
		if !t.rowid {
			if e := scan(t.scope, podcast); e != nil {
				return e
			}
			continue
		}
		var rows []string
		if e := c.read(ctx, func(q *sql.Conn) error {
			var e error
			rows, e = companionIDs(ctx, q, `SELECT rowid FROM "`+t.name+`" WHERE `+t.scope, podcast)
			return e
		}); e != nil {
			return e
		}
		for part := range slices.Chunk(rows, 200) {
			list, e := json.Marshal(part)
			if e != nil {
				return e
			}
			if e = scan(`rowid IN (SELECT CAST(value AS INTEGER) FROM json_each(?1))`, string(list)); e != nil {
				return e
			}
			if len(v.due) == 0 {
				return nil
			}
		}
	}
	return nil
}

// searchFiles looks into the pictures, chapters and transcripts that were
// stored since the first due address appeared. Recordings are not read again:
// each was fetched from an address that is kept, and that has whatever the
// server could have written into the file.
func (v *unusedLocators) searchFiles(ctx context.Context, r *archiveRoots, podcast string, matcher *secretMatcher, now time.Time) error {
	var ids []string
	if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		ids, e = companionIDs(ctx, q, `SELECT a.asset_id FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained' AND a.kind IN ('artwork','chapter-art','note-image','chapters','transcript')`, podcast)
		return e
	}); e != nil || len(ids) == 0 || len(v.due) == 0 {
		return e
	}
	d, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return e
	}
	defer d.Close()
	longest := 0
	for s := range v.owners {
		longest = max(longest, len(s))
	}
	look := func(id string) error {
		f, e := inspectIntentFile(d, companionFilename(id))
		if e != nil {
			return e
		}
		if f == nil {
			return errAcquisitionHeld // unknown content
		}
		defer f.close()
		if f.keptFor(now) > now.Sub(v.seen)+time.Hour {
			return nil
		}
		checking("addresses in an extra")
		// Overlapping pieces, so that a value across a border is found.
		piece := make([]byte, 1<<20+2*longest)
		for at := int64(0); at < f.size; at += 1 << 20 {
			n, e := f.data().ReadAt(piece, at)
			if e != nil && !errors.Is(e, io.EOF) {
				return e
			}
			if e = v.search(ctx, matcher, string(piece[:n])); e != nil {
				return e
			}
		}
		// Only a complete search shows that a value is nowhere.
		var now unix.Stat_t
		if unix.Fstat(int(f.file.Fd()), &now) != nil || !statStable(f.opened, now) {
			return errInspectionUncertain
		}
		return f.verdict(nil)
	}
	for _, id := range ids {
		if e = look(id); e != nil || len(v.due) == 0 {
			return e
		}
	}
	return nil
}
