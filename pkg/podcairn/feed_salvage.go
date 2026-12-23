package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// feedChannelEnd closes the reduced documents that examine one entry each.
const feedChannelEnd = "</channel></rss>"

// parseFeedScopedWithBudgets reads a complete feed. If that is refused, slips in
// the text are repaired where only one reading is possible. Entries that are
// still damaged are left out, so that they do not keep every other episode from
// being archived. Such a feed is partial: an episode that it does not show is
// not taken for withdrawn, and the next check reads the feed again in full.
func parseFeedScopedWithBudgets(data []byte, header http.Header, effective string, budget resourceBudgets) (*RSSFeed, error) {
	feed, refused := parseWholeFeed(data, header, effective, budget)
	if refused == nil {
		feed.leaveOutUnusable(false)
		return feed, nil
	}
	if feedLimitReached(refused) {
		return nil, refused
	}
	if repaired, ok := repairFeedText(data, header, budget); ok {
		data = repaired
		if feed, e := parseWholeFeed(data, header, effective, budget); e == nil && len(feed.Channel.Items) > 0 {
			slog.Info("slips in the text of a feed are repaired", "reason", failureReason(refused))
			feed.leaveOutUnusable(true)
			return feed, nil
		} else if e != nil && feedLimitReached(e) {
			return nil, e
		}
	}
	sound, omitted := withoutDamagedEntries(data, func(entry []byte) bool {
		_, e := parseWholeFeed(entry, header, effective, budget)
		return e == nil || feedLimitReached(e)
	})
	if omitted == 0 {
		return nil, refused
	}
	feed, e := parseWholeFeed(sound, header, effective, budget)
	if e != nil || len(feed.Channel.Items) == 0 {
		return nil, refused
	}
	feed.partial, feed.omitted = true, omitted
	feed.leaveOutUnusable(true)
	slog.Warn("damaged entries of a feed are left out", "entries", feed.omitted, "read", len(feed.Channel.Items), "reason", failureReason(refused))
	return feed, nil
}

// leaveOutUnusable removes entries that are well-formed, but whose identity or
// address the archive cannot store. With no other entry the feed stays as it
// is and is refused when it is accepted. After a repair, an undecodable byte in
// an identity or address leaves its real value open.
func (f *RSSFeed) leaveOutUnusable(repaired bool) {
	unusable := func(item RSSItem) bool {
		ep, e := observe(item)
		return e != nil || len(ep.GUID) > maxLocatorBytes || len(ep.EnclosureURL) > maxLocatorBytes || repaired && strings.ContainsRune(ep.GUID+ep.EnclosureURL, utf8.RuneError)
	}
	items := f.Channel.Items
	first := slices.IndexFunc(items, unusable)
	if first < 0 {
		return
	}
	kept := slices.Clone(items[:first])
	for _, item := range items[first+1:] {
		if !unusable(item) {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		return
	}
	slog.Warn("unusable entries of a feed are left out", "entries", len(items)-len(kept), "read", len(kept))
	f.partial, f.omitted = true, f.omitted+len(items)-len(kept)
	f.Channel.Items = kept
}

// A limit is a property of the whole document, not of one entry.
func feedLimitReached(e error) bool {
	return errors.Is(e, errFeedCapacity) || errors.Is(e, errBodyLimit)
}

// repairFeedText corrects what XML does not allow, but what has one meaning
// only: "&" without a known entity stands for itself, and control characters
// have no meaning. In UTF-8, an undecodable byte becomes the replacement
// character. Nothing else is guessed; tags and quotes stay as they are.
func repairFeedText(data []byte, header http.Header, budget resourceBudgets) ([]byte, bool) {
	head := feedElementEnd(data, "<channel")
	if head < 0 {
		return nil, false
	}
	charset, headerXML, e := feedHTTPCharset(header)
	if e != nil {
		return nil, false
	}
	_, evidence, e := normalizeFeedXML(data[:head], charset, headerXML, budget.FeedBytes)
	if e != nil {
		return nil, false
	}
	var out bytes.Buffer
	last := 0
	replace := func(start, end int, with string) {
		out.Write(data[last:start])
		out.WriteString(with)
		last = end
	}
	literal := 0 // the end of the current CDATA section or comment
	for i := head; i < len(data); i++ {
		switch c := data[i]; {
		case c == '<' && i >= literal:
			literal = max(literal, literalEnd(data, i))
		case c < 0x20 && c != '\t' && c != '\n' && c != '\r':
			replace(i, i+1, "")
		case c == '&' && i >= literal:
			end, valid := feedReference(data[i:])
			switch {
			case valid:
			case end > 0:
				replace(i, i+end, "")
				i += end - 1
			default:
				replace(i, i+1, "&amp;")
			}
		case c >= utf8.RuneSelf && evidence.Encoding == "utf-8":
			r, n := utf8.DecodeRune(data[i:])
			switch {
			case r == utf8.RuneError && n == 1:
				replace(i, i+1, "\ufffd")
			case r == 0xfffe || r == 0xffff:
				replace(i, i+n, "")
			}
			i += n - 1
		}
	}
	if last == 0 {
		return nil, false
	}
	out.Write(data[last:])
	return out.Bytes(), true
}

// feedReference examines the reference at the start of data. A numeric one to a
// character that XML does not allow is reported with its length, to be removed.
func feedReference(data []byte) (int, bool) {
	end := bytes.IndexByte(data[:min(len(data), 40)], ';')
	if end < 2 {
		return 0, false
	}
	name := string(data[1:end])
	if name[0] != '#' {
		if _, ok := xml.HTMLEntity[name]; ok {
			return 0, true
		}
		return 0, slices.Contains([]string{"amp", "lt", "gt", "quot", "apos"}, name)
	}
	digits, base := name[1:], 10
	if strings.HasPrefix(digits, "x") {
		digits, base = digits[1:], 16
	}
	n, e := strconv.ParseUint(digits, base, 32)
	if e != nil {
		return 0, false
	}
	allowed := n == '\t' || n == '\n' || n == '\r' || n >= 0x20 && n < 0xd800 || n >= 0xe000 && n < 0xfffe || n >= 0x10000 && n <= utf8.MaxRune
	return end + 1, allowed
}

// literalEnd returns the end of the CDATA section or comment that starts at
// at, or 0 if none starts there or it has no end.
func literalEnd(data []byte, at int) int {
	for _, section := range [][2]string{{"<!--", "-->"}, {"<![CDATA[", "]]>"}} {
		if bytes.HasPrefix(data[at:], []byte(section[0])) {
			start := at + len(section[0])
			if end := bytes.Index(data[start:], []byte(section[1])); end >= 0 {
				return start + end + len(section[1])
			}
		}
	}
	return 0
}

// withoutDamagedEntries examines each entry in a document of its own, below the
// feed's own rss and channel elements with their namespaces and base address.
// It works on the original bytes, because one undecodable byte also refuses a
// whole document. Encodings that do not contain ASCII as it is find no entry.
func withoutDamagedEntries(data []byte, sound func([]byte) bool) ([]byte, int) {
	head := feedElementEnd(data, "<channel")
	if head < 0 {
		return nil, 0
	}
	var kept bytes.Buffer
	var document []byte
	last, omitted := 0, 0
	feedEntries(data, head, func(start, end int) {
		document = append(append(append(document[:0], data[:head]...), data[start:end]...), feedChannelEnd...)
		if sound(document) {
			return
		}
		kept.Write(data[last:start])
		last = end
		omitted++
	})
	kept.Write(data[last:])
	return kept.Bytes(), omitted
}

// feedElementEnd returns the position after the first start tag called name,
// or -1. A quoted attribute value can contain ">".
func feedElementEnd(data []byte, name string) int {
	for at := 0; ; {
		at = nextFeedMarkup(data, at)
		if at < 0 {
			return -1
		}
		if !feedTag(data[at:], name) {
			at++
			continue
		}
		var quote byte
		for i := at; i < len(data); i++ {
			switch c := data[i]; {
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '"' || c == '\'':
				quote = c
			case c == '>':
				if data[i-1] == '/' {
					return -1
				}
				return i + 1
			}
		}
		return -1
	}
}

// feedEntries reports each entry from "<item" to the next "</item>". An entry
// that is not closed takes the following one with it.
func feedEntries(data []byte, at int, found func(start, end int)) {
	start := -1
	for {
		at = nextFeedMarkup(data, at)
		if at < 0 {
			return
		}
		switch {
		case start < 0 && feedTag(data[at:], "<item"):
			start = at
		case start >= 0 && feedTag(data[at:], "</item"):
			end := bytes.IndexByte(data[at:], '>')
			if end < 0 {
				return
			}
			found(start, at+end+1)
			at, start = at+end, -1
		}
		at++
	}
}

func feedTag(data []byte, name string) bool {
	return len(data) > len(name) && string(data[:len(name)]) == name && bytes.IndexByte([]byte(" \t\r\n/>"), data[len(name)]) >= 0
}

// nextFeedMarkup finds the next "<" outside comments and CDATA sections, whose
// text can look like an entry. One without an end is damaged and hides nothing.
func nextFeedMarkup(data []byte, at int) int {
	for at < len(data) {
		n := bytes.IndexByte(data[at:], '<')
		if n < 0 {
			return -1
		}
		at += n
		end := literalEnd(data, at)
		if end == 0 {
			return at
		}
		at = end
	}
	return -1
}

const damagedEntryReason = "damaged-entry"

// recordDamagedEntries keeps one observation while the accepted feed has
// damaged entries. It has no identity, so it never affects an episode.
func recordDamagedEntries(ctx context.Context, tx *sql.Tx, podcast string, source int64, omitted int) error {
	if _, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind='unresolved' AND reason='`+damagedEntryReason+`'`, podcast); e != nil || omitted == 0 {
		return e
	}
	id, e := randomName("")
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO observations(observation_id,podcast_id,source_generation,kind,fingerprint,reason,private_data) VALUES(?,?,?,'unresolved',?,'`+damagedEntryReason+`',X'7B7D')`, id, podcast, source, catalogueDigest([]byte("unresolved\x00"+damagedEntryReason)))
	return e
}
