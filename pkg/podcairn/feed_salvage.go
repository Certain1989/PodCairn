package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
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
func parseFeedScopedWithBudgets(data []byte, header http.Header, effective string, budget resourceBudgets) (_ *RSSFeed, fault error) {
	defer contained("damaged feed", errXMLBounds, &fault)
	checking("damaged feed")
	feed, refused := parseWholeFeed(data, header, effective, budget)
	if refused == nil {
		feed.leaveOutUnusable(nil)
		return feed, nil
	}
	head := feedElementEnd(data, "<channel")
	if feedLimitReached(refused) || head < 0 {
		return nil, refused
	}
	// The strict reading may have stopped before it counted everything. What is
	// repaired or left out below still counts towards the limits of the feed.
	if feedExceeds(data, budget) {
		return nil, errFeedCapacity
	}
	repaired, left, ok := repairFeedText(data, head, header, budget)
	if !ok {
		return nil, refused
	}
	if feed, e := parseWholeFeed(repaired, header, effective, budget); e != nil {
		if feedLimitReached(e) {
			return nil, e
		}
	} else if len(feed.Channel.Items) > 0 {
		feed.partial, feed.omitted = len(left) > 0, len(left)
		if !feed.leaveOutUnusable(left) {
			return nil, refused
		}
		slog.Warn("a damaged feed is repaired", "entries left out", feed.omitted, "read", len(feed.Channel.Items), "reason", failureReason(refused))
		return feed, nil
	}
	sound, damaged, ok := withoutDamagedEntries(repaired, head, salvageWork(len(data)), func(entry []byte) bool {
		_, e := parseWholeFeed(entry, header, effective, budget)
		return e == nil || feedLimitReached(e)
	})
	if !ok || len(damaged) == 0 {
		return nil, refused
	}
	feed, e := parseWholeFeed(sound, header, effective, budget)
	if e != nil || len(feed.Channel.Items) == 0 {
		return nil, refused
	}
	left = append(left, damaged...)
	feed.partial, feed.omitted = true, len(left)
	if !feed.leaveOutUnusable(left) {
		return nil, refused
	}
	slog.Warn("damaged entries of a feed are left out", "entries", feed.omitted, "read", len(feed.Channel.Items), "reason", failureReason(refused))
	return feed, nil
}

// salvageWork bounds the bytes that are read again to examine single entries.
// Each is read below the feed's own first elements, which a hostile feed can
// make long.
func salvageWork(size int) int { return 8*size + 64<<20 }

// feedExceeds counts entries and markup in a document that can't be parsed.
func feedExceeds(data []byte, budget resourceBudgets) bool {
	scan := scanFeed(data)
	items, markup := 0, 0
	for at := scan.next(0); at >= 0; at = scan.next(at + 1) {
		if markup++; feedTag(data[at:], "<item") {
			items++
		}
	}
	return items > budget.FeedItems || markup > max(maxXMLTokens, budget.FeedBytes/8)
}

// leaveOutUnusable removes entries that are well-formed, but whose identity or
// address the archive cannot store. An entry that shares its GUID or its audio
// with one that is left out goes too: only both together show whether the feed
// contradicts itself. It reports false, and changes nothing, if no entry is
// left; a feed without damaged entries is then refused when it is accepted.
func (f *RSSFeed) leaveOutUnusable(left []feedDeclaration) bool {
	items := f.Channel.Items
	out := make([]bool, len(items))
	guids, addresses, relative := map[string]bool{}, map[string]bool{}, map[string]bool{}
	declare := func(guid, address string) {
		if guid = strings.TrimSpace(guid); guid != "" {
			guids[guid] = true
		}
		if u, e := url.Parse(address); e == nil && address != "" && !u.IsAbs() {
			relative[addressEnd(u)] = true
		} else if address != "" {
			addresses[address] = true
		}
	}
	for _, v := range left {
		for _, guid := range v.guids {
			declare(guid, "")
		}
		for _, address := range v.addresses {
			declare("", address)
		}
	}
	named := func(address string) bool {
		if addresses[address] || len(relative) == 0 || address == "" {
			return addresses[address]
		}
		u, e := url.Parse(address)
		return e != nil || relative[addressEnd(u)]
	}
	for i, item := range items {
		ep, e := observe(item)
		if out[i] = e != nil || len(ep.GUID) > maxLocatorBytes || len(ep.EnclosureURL) > maxLocatorBytes; out[i] {
			declare(item.GUID, item.Enclosure.URL)
			left = append(left, feedDeclaration{[]string{item.GUID}, []string{item.Enclosure.URL}})
		}
	}
	f.left = left
	if len(guids)+len(addresses)+len(relative) == 0 {
		return true
	}
	kept := make([]RSSItem, 0, len(items))
	for i, item := range items {
		if !out[i] && !guids[strings.TrimSpace(item.GUID)] && !named(item.Enclosure.URL) {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 || len(kept) == len(items) {
		return len(kept) > 0
	}
	slog.Warn("unusable entries of a feed are left out", "entries", len(items)-len(kept), "read", len(kept))
	f.partial, f.omitted = true, f.omitted+len(items)-len(kept)
	f.Channel.Items = kept
	return true
}

// addressEnd is the part of an address that no base can change. Which one
// applies to a relative address in a damaged entry can't be told for certain,
// so that every address with the same end may be the one that it names.
func addressEnd(u *url.URL) string {
	name := u.Path[strings.LastIndexByte(u.Path, '/')+1:]
	if name == "." || name == ".." {
		name = ""
	}
	return name + "?" + u.RawQuery
}

// feedDeclaration is what a damaged entry says about its episode.
type feedDeclaration struct{ guids, addresses []string }

var feedAddressAttribute = regexp.MustCompile(`\surl\s*=\s*(?:"([^"]*)"|'([^']*)')`)

// declaredIn reads the GUIDs and audio addresses of an entry that can't be
// parsed. They only serve to leave out other entries, never to accept one.
func declaredIn(entry []byte) (v feedDeclaration) {
	text := func(b []byte) string {
		b = bytes.TrimSpace(b)
		s := ""
		if inner, ok := bytes.CutPrefix(b, []byte("<![CDATA[")); ok {
			s = string(bytes.TrimSuffix(inner, []byte("]]>")))
		} else {
			s = html.UnescapeString(string(b))
		}
		return strings.Map(func(r rune) rune {
			if r < 0x20 {
				return -1
			}
			return r
		}, s)
	}
	scan := scanFeed(entry)
	guid := -1 // where the text of the open GUID starts
	for at := scan.next(0); at >= 0; at = scan.next(at + 1) {
		tag := entry[at:]
		if guid >= 0 {
			v.guids, guid = append(v.guids, text(entry[guid:at])), -1
		}
		start := feedTag(tag, "<guid")
		if !start && !feedTag(tag, "<enclosure") {
			continue
		}
		// "<" can't occur within a tag. One that is reached first ends it.
		end := 1 + bytes.IndexAny(tag[1:], "<>")
		if end == 0 {
			break
		}
		if start && tag[end] == '>' {
			guid = at + end + 1
		} else if m := feedAddressAttribute.FindSubmatch(tag[:end]); !start && m != nil {
			v.addresses = append(v.addresses, text(append(m[1], m[2]...)))
		}
	}
	return v
}

// A limit is a property of the whole document, not of one entry.
func feedLimitReached(e error) bool {
	return errors.Is(e, errFeedCapacity) || errors.Is(e, errBodyLimit)
}

// feedProse are the elements whose text describes and never identifies.
var feedProse = []string{"title", "description", "encoded", "summary", "subtitle", "author", "keywords", "copyright", "category", "person", "creator", "name"}

type feedEdit struct {
	start, end int
	with       string
	uncertain  bool // the original value stays unknown and may identify something
}

const maxFeedEdits = 1 << 20

// repairFeedText corrects what XML does not allow, but what has one meaning
// only: "&" without a known entity stands for itself, and control characters
// have no meaning. In UTF-8, an undecodable byte becomes the replacement
// character. Tags and quotes stay as they are. Where a dropped or replaced
// character may belong to an identity or address, the entry is left out; outside
// the entries, the feed is not repaired.
func repairFeedText(data []byte, head int, header http.Header, budget resourceBudgets) ([]byte, []feedDeclaration, bool) {
	charset, headerXML, e := feedHTTPCharset(header)
	if e != nil {
		return nil, nil, false
	}
	_, evidence, e := normalizeFeedXML(data[:head], charset, headerXML, budget.FeedBytes)
	if e != nil {
		return nil, nil, false
	}
	edits, ok := feedEdits(data, head, evidence.Encoding == "utf-8")
	if !ok {
		return nil, nil, false
	}
	var out bytes.Buffer
	var left []feedDeclaration
	last, next := 0, 0
	apply := func(until int) bool {
		for ; next < len(edits) && edits[next].start < until; next++ {
			v := edits[next]
			if v.uncertain {
				return false
			}
			out.Write(data[last:v.start])
			out.WriteString(v.with)
			last = v.end
		}
		return true
	}
	feedEntries(data, head, func(start, end int) bool {
		if ok = apply(start); !ok {
			return false
		}
		out.Write(data[last:start])
		last = start
		before := out.Len()
		if !apply(end) {
			out.Truncate(before)
			left = append(left, declaredIn(data[start:end]))
			last = end
			for next < len(edits) && edits[next].start < end {
				next++
			}
		}
		return true
	})
	if !ok || !apply(len(data)) {
		return nil, nil, false
	}
	out.Write(data[last:])
	return out.Bytes(), left, true
}

func feedEdits(data []byte, head int, utf8Text bool) ([]feedEdit, bool) {
	scan := scanFeed(data)
	var edits []feedEdit
	element, prose := "", true // the innermost open element, if text belongs to it
	tag, quote := false, byte(0)
	literal := 0 // the end of the current CDATA section or comment
	for i := head; i < len(data) && len(edits) <= maxFeedEdits; i++ {
		c := data[i]
		certain := prose && !tag || element == "category"
		switch {
		case c < 0x20 && c != '\t' && c != '\n' && c != '\r':
			edits = append(edits, feedEdit{i, i + 1, "", !certain})
		case c >= utf8.RuneSelf && utf8Text:
			r, n := utf8.DecodeRune(data[i:])
			switch {
			case r == utf8.RuneError && n == 1:
				edits = append(edits, feedEdit{i, i + 1, "\ufffd", !certain})
			case r == 0xfffe || r == 0xffff:
				edits = append(edits, feedEdit{i, i + n, "", !certain})
			}
			i += n - 1
		case i < literal:
		case c == '&':
			end, valid := feedReference(data[i:])
			switch {
			case valid:
			case end > 0:
				edits = append(edits, feedEdit{i, i + end, "", !certain})
				i += end - 1
			default:
				edits = append(edits, feedEdit{i, i + 1, "&amp;", !certain && brokenReference(data[i+1:])})
			}
		case c == '<':
			if literal = max(literal, scan.literalEnd(i)); i < literal {
				continue
			}
			tag, quote = true, 0 // a quoted value can't contain "<"
			name := data[i+1 : min(len(data), i+80)]
			if n := bytes.IndexAny(name, " \t\r\n/>"); n >= 0 {
				name = name[:n]
			}
			if colon := bytes.IndexByte(name, ':'); colon >= 0 {
				name = name[colon+1:]
			}
			// After an end tag, text belongs to no element that is read.
			element = strings.ToLower(string(name))
			prose = element == "" || slices.Contains(feedProse, element)
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case tag && (c == '"' || c == '\''):
			quote = c
		case tag && c == '>':
			tag = false
			if data[i-1] == '/' {
				element, prose = "", true
			}
		}
	}
	return edits, len(edits) <= maxFeedEdits
}

// brokenReference recognizes a reference that only lacks its end. It may stand
// for a character or for itself. As in HTML, a letter, digit or "=" after the
// name of a character makes it another name, such as that of a query value.
func brokenReference(data []byte) bool {
	if bytes.HasPrefix(data, []byte("#")) {
		return true
	}
	n := 0
	for n < len(data) && n < 5 && data[n] >= 'a' && data[n] <= 'z' {
		n++
	}
	if !slices.Contains([]string{"amp", "lt", "gt", "quot", "apos"}, string(data[:n])) {
		return false
	}
	return n == len(data) || data[n] != '=' && data[n] != '_' && (data[n] < '0' || data[n] > '9') && (data[n]|0x20 < 'a' || data[n]|0x20 > 'z')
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

// feedScan finds markup in a document that may be damaged. It knows the last
// end of a comment and CDATA section, so that openings without an end don't
// each cost a search through the rest of the document.
type feedScan struct {
	data               []byte
	comments, sections int
}

func scanFeed(data []byte) feedScan {
	return feedScan{data, bytes.LastIndex(data, []byte("-->")), bytes.LastIndex(data, []byte("]]>"))}
}

// literalEnd returns the end of the CDATA section or comment that starts at
// at, or 0 if none starts there or it has no end.
func (s feedScan) literalEnd(at int) int {
	for _, section := range []struct {
		start, end string
		last       int
	}{{"<!--", "-->", s.comments}, {"<![CDATA[", "]]>", s.sections}} {
		start := at + len(section.start)
		if start <= section.last && bytes.HasPrefix(s.data[at:], []byte(section.start)) {
			return start + bytes.Index(s.data[start:], []byte(section.end)) + len(section.end)
		}
	}
	return 0
}

// next finds the next "<" outside comments and CDATA sections, whose text can
// look like an entry. One without an end is damaged and hides nothing.
func (s feedScan) next(at int) int {
	for at < len(s.data) {
		n := bytes.IndexByte(s.data[at:], '<')
		if n < 0 {
			return -1
		}
		at += n
		end := s.literalEnd(at)
		if end == 0 {
			return at
		}
		at = end
	}
	return -1
}

// withoutDamagedEntries examines each entry in a document of its own, below the
// feed's own rss and channel elements with their namespaces and base address.
// It works on the original bytes, because one undecodable byte also refuses a
// whole document. Encodings that do not contain ASCII as it is find no entry.
// It reports false if that needs more than the given number of bytes read.
func withoutDamagedEntries(data []byte, head, work int, sound func([]byte) bool) ([]byte, []feedDeclaration, bool) {
	var kept bytes.Buffer
	var document []byte
	var left []feedDeclaration
	last := 0
	feedEntries(data, head, func(start, end int) bool {
		if work -= head + end - start; work < 0 {
			return false
		}
		document = append(append(append(document[:0], data[:head]...), data[start:end]...), feedChannelEnd...)
		if !sound(document) {
			kept.Write(data[last:start])
			last = end
			left = append(left, declaredIn(data[start:end]))
		}
		return true
	})
	kept.Write(data[last:])
	return kept.Bytes(), left, work >= 0
}

// feedElementEnd returns the position after the first start tag called name,
// or -1. A quoted attribute value can contain ">".
func feedElementEnd(data []byte, name string) int {
	scan := scanFeed(data)
	for at := 0; ; {
		at = scan.next(at)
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
func feedEntries(data []byte, at int, found func(start, end int) bool) {
	scan := scanFeed(data)
	start := -1
	for {
		at = scan.next(at)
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
			if !found(start, at+end+1) {
				return
			}
			at, start = at+end, -1
		}
		at++
	}
}

func feedTag(data []byte, name string) bool {
	return len(data) > len(name) && string(data[:len(name)]) == name && bytes.IndexByte([]byte(" \t\r\n/>"), data[len(name)]) >= 0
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
