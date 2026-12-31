package podcairn

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

const atomNS = "http://www.w3.org/2005/Atom"

// maxFeedPages bounds one paged feed (RFC 5005). The configured feed size and
// item limits apply to all pages together, not to each one.
const maxFeedPages = 5000

// maxRepeatedPages is after how many pages in a row that were sent before,
// each at an address of its own, a feed is taken to be at its end.
const maxRepeatedPages = 3

// maxItemSupplements is how often other pages can add to one item. Usually it
// moves from one page to the next once.
const maxItemSupplements = 16

// nextPageLink returns the address of an atom:link with rel="next".
func nextPageLink(el publisherElement) string {
	if el.Name != (xml.Name{Space: atomNS, Local: "link"}) {
		return ""
	}
	var rel, href string
	for _, a := range el.Attr {
		if a.Name.Space != "" {
			continue
		}
		switch a.Name.Local {
		case "rel":
			rel = a.Value
		case "href":
			href = strings.TrimSpace(a.Value)
		}
	}
	if !strings.EqualFold(strings.TrimSpace(rel), "next") {
		return ""
	}
	return href
}

// supplement adds what another page says about the same item, such as a
// transcript that came after the first page was read. Otherwise the first holds.
func (item *RSSItem) supplement(other RSSItem) error {
	if *item == other {
		return nil
	}
	var known, more []companionDeclaration
	var formats, others []RSSEnclosure
	for _, v := range []struct {
		raw string
		to  any
	}{{item.CompanionJSON, &known}, {other.CompanionJSON, &more}, {item.AlternateJSON, &formats}, {other.AlternateJSON, &others}} {
		if v.raw != "" && json.Unmarshal([]byte(v.raw), v.to) != nil {
			return errXMLBounds
		}
	}
	for _, v := range []struct{ to, from *string }{{&item.ITunesImage.Href, &other.ITunesImage.Href}, {&item.MediaImage, &other.MediaImage}} {
		if *v.to == "" {
			*v.to = *v.from
		} else if *v.from != "" && *v.from != *v.to {
			more = append(more, companionDeclaration{Kind: "artwork", URL: *v.from})
		}
	}
	changed := false
	for _, v := range more {
		n := slices.IndexFunc(known, func(k companionDeclaration) bool { k.Relation = v.Relation; return k == v })
		switch {
		case n >= 0:
			if known[n].Relation != v.Relation {
				known[n].Relation, changed = "", true
			}
		case len(known) >= maxEpisodeCompanionDeclarations:
			item.CompanionOverflow, item.CompanionOverflowUnknown = true, true
		default:
			known, changed = append(known, v), true
		}
	}
	if changed {
		b, e := json.Marshal(known)
		if e != nil {
			return e
		}
		item.CompanionJSON = string(b)
	}
	changed = false
	for _, v := range others {
		if slices.Contains(formats, v) {
			continue
		}
		if len(formats) >= 64 {
			item.AlternateOverflow = true
			break
		}
		formats, changed = append(formats, v), true
	}
	if changed {
		b, e := json.Marshal(formats)
		if e != nil {
			return e
		}
		item.AlternateJSON = string(b)
	}
	item.AlternateOverflow = item.AlternateOverflow || other.AlternateOverflow
	if other.CompanionOverflow {
		item.CompanionOverflow = true
		item.CompanionOverflowUnknown = item.CompanionOverflowUnknown || other.CompanionOverflowUnknown || other.CompanionOmitted != item.CompanionOmitted
	}
	if item.ContentEncoded == "" {
		item.ContentEncoded, item.NoteBases.Encoded = other.ContentEncoded, other.NoteBases.Encoded
	}
	if item.ITunesSummary == "" {
		item.ITunesSummary, item.NoteBases.Summary = other.ITunesSummary, other.NoteBases.Summary
	}
	if e := item.supplementMetadata(other.PublisherMetadata); e != nil {
		return e
	}
	for _, v := range []struct{ to, from *string }{{&item.StandardEnclosuresJSON, &other.StandardEnclosuresJSON}, {&item.FallbackEnclosuresJSON, &other.FallbackEnclosuresJSON}, {&item.ITunesDuration, &other.ITunesDuration}, {&item.Enclosure.Type, &other.Enclosure.Type}} {
		if *v.to == "" {
			*v.to = *v.from
		}
	}
	return nil
}

// keptSize is about what the texts of an item take when they are kept.
func (item *RSSItem) keptSize() (n int) {
	for _, v := range []string{item.MediaImage, item.PublisherMetadata, item.AlternateJSON, item.CompanionOmitted, item.CompanionJSON, item.Title, item.Description, item.ContentEncoded, item.ITunesSummary, item.Enclosure.URL, item.StandardEnclosuresJSON, item.FallbackEnclosuresJSON, item.GUID, item.RawBlankGUID, item.SharedGUID, item.PubDate, item.ITunesDuration, item.ITunesImage.Href, item.NoteBases.Description, item.NoteBases.Summary, item.NoteBases.Encoded} {
		n += len(v)
	}
	return n
}

// listedMetadata names what an item can declare several times. The rest is one
// statement, for which the first page holds.
var listedMetadata = []string{"person", "image", "alternateEnclosure", "transcript", "soundbite", "socialInteract", "txt", "contentLink"}

func (item *RSSItem) supplementMetadata(other string) error {
	if item.PublisherMetadata == "" || other == "" || item.PublisherMetadata == other {
		item.PublisherMetadata = cmp.Or(item.PublisherMetadata, other)
		return nil
	}
	var known, more []publisherElement
	if json.Unmarshal([]byte(item.PublisherMetadata), &known) != nil || json.Unmarshal([]byte(other), &more) != nil {
		return errXMLBounds
	}
	names, same, count := map[xml.Name]bool{}, map[string]bool{}, len(known)
	for _, el := range known {
		names[canonicalFeedName(el.Name)] = true
		same[metadataKey(el)] = true
	}
	for _, el := range more {
		name, key := canonicalFeedName(el.Name), metadataKey(el)
		if same[key] || names[name] && !(name.Space == podcastNamespace && slices.Contains(listedMetadata, name.Local)) {
			continue
		}
		same[key] = true
		known = append(known, el)
	}
	if len(known) == count {
		return nil
	}
	var e error
	item.PublisherMetadata, e = publisherMetadataJSON(known)
	return e
}

// scopePhotos notes the address of the page that a relative photo of a person
// belongs to. It is only needed if it means another file on the first page.
func (item *RSSItem) scopePhotos(first, page string) error {
	if !strings.Contains(item.PublisherMetadata, `"Local":"img"`) || addressFolder(first) == addressFolder(page) {
		return nil
	}
	var elements []publisherElement
	if json.Unmarshal([]byte(item.PublisherMetadata), &elements) != nil {
		return errXMLBounds
	}
	changed := false
	for i := range elements {
		el := &elements[i]
		if img := unqualifiedAttribute(el.Attr, "img"); el.ReferenceBase == "" && img != "" && companionURL(first, img) != companionURL(page, img) {
			el.ReferenceBase, changed = page, true
		}
	}
	if !changed {
		return nil
	}
	var e error
	item.PublisherMetadata, e = publisherMetadataJSON(elements)
	return e
}

func addressFolder(raw string) string {
	u, e := url.Parse(raw)
	if e != nil {
		return raw
	}
	return u.ResolveReference(&url.URL{Path: "."}).String()
}

// metadataKey is the same for a declaration that was read from another page at
// the same place.
func metadataKey(el publisherElement) string {
	if el.ReferenceBase != "" {
		el.ReferenceBase = addressFolder(el.ReferenceBase)
	}
	for _, part := range el.Parts {
		if part.Element != nil {
			el.Parts = slices.Clone(el.Parts)
			break
		}
	}
	for i, part := range el.Parts {
		if part.Element != nil {
			el.Parts[i] = publisherPart{Text: metadataKey(*part.Element)}
		}
	}
	b, _ := json.Marshal(el)
	return string(b)
}

// ownStop tells a failure that comes from this program, not from the page: the
// refresh was cancelled or ran out of its own time or transfer budget. A page
// that is slow, blocked or broken is the publisher's and gives nil.
func ownStop(client HTTPClient, e error) error {
	if c, ok := client.(*checkedClient); ok && c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, errBudget) {
		return e
	}
	return nil
}

// appendFeedPages follows the publisher's next links and adds the older items
// to first. The channel, its validators and its relocation evidence stay those
// of the first page. A further page that cannot be read ends the snapshot as
// partial: what was read is accepted, the episodes it does not show are not
// taken for withdrawn, and the next refresh reads all pages again. When this
// program itself stopped the refresh, nothing is accepted.
func appendFeedPages(client HTTPClient, budget resourceBudgets, first *RSSFeed, requested, effective string, size, limit int, retain func(*feedReferenceEvidence) error) error {
	first.pages = 1
	visited := map[string]bool{requested: true, effective: true}
	// The same item on two pages differs in the page address its evidence
	// was read from, so compare what the publisher declared.
	type declaration struct{ guid, url, length, title, date, description string }
	declared := func(v *RSSItem) declaration {
		return declaration{v.GUID, v.Enclosure.URL, v.Enclosure.Length, v.Title, v.PubDate, v.Description}
	}
	seen := map[declaration]int{}
	for i := range first.Channel.Items {
		seen[declared(&first.Channel.Items[i])] = i
	}
	contents := func(items []RSSItem) string {
		h := sha256.New()
		for i := range items {
			fmt.Fprintf(h, "%q", declared(&items[i]))
		}
		return string(h.Sum(nil))
	}
	supplements := map[int]int{}
	kept := 0
	for i := range first.Channel.Items {
		kept += first.Channel.Items[i].keptSize()
	}
	// The same proportion as for one page.
	most := max(kept, 4*budget.FeedBytes)
	read, repeats := map[string]bool{contents(first.Channel.Items): true}, 0
	for next := first.Channel.next; next != ""; first.pages++ {
		if visited[next] {
			// Everything the publisher links to has been read.
			first.note("feed page links to a page that was already read", "pages", first.pages)
			return nil
		}
		if first.pages == limit {
			first.morePages = true
			if limit == maxFeedPages {
				return errFeedCapacity
			}
			return nil
		}
		if !validNewLocator(next) {
			// It can never be read, so refusing the feed would not help.
			first.note("feed names a further page with an unusable address", "pages", first.pages)
			first.partial = true
			return nil
		}
		visited[next] = true
		// A page address repeats what the feed's own address carries, such as
		// an access key, and has to be retained before it is requested.
		address := &feedReferenceEvidence{}
		address.protect(effective, next, feedLocator|feedAddress)
		if retain != nil {
			if e := retain(address); e != nil {
				return e
			}
		}
		page, e := fetchFeedPage(client, budget, next, FeedValidators{}, retain)
		if e != nil {
			if stopped := ownStop(client, e); stopped != nil {
				return stopped
			}
		}
		if errors.Is(e, errFeedCapacity) {
			return e
		}
		if e != nil {
			first.note("a further page of a feed cannot be read; the pages before it are used", "pages", first.pages, "reason", failureReason(e))
			first.partial = true
			return nil
		}
		same := contents(page.feed.Channel.Items)
		if read[same] {
			repeats++ // only counted if anything of it is kept
		} else {
			read[same], repeats = true, 0
			size += page.size
		}
		if size > budget.FeedBytes {
			return errFeedCapacity
		}
		for _, refs := range []*feedReferenceEvidence{address, page.redirects} {
			for raw, kind := range refs.refs {
				first.redirectRefs.add(raw, kind)
			}
			first.redirectRefs.incomplete = first.redirectRefs.incomplete || refs.incomplete
		}
		refs := first.privateRefs
		if repeats == 0 {
			refs.byteLimit = min(refs.byteLimit+page.feed.privateRefs.byteLimit, 4*budget.FeedBytes)
			refs.markup.total += page.feed.privateRefs.markup.total
			first.omitted += page.feed.omitted
		}
		for raw, kind := range page.feed.privateRefs.refs {
			// Relative references belong to the page that declared them.
			refs.protect(page.effective, raw, kind)
		}
		refs.incomplete = refs.incomplete || page.feed.privateRefs.incomplete
		if refs.markup.total > 4*budget.FeedBytes {
			return errFeedCapacity
		}
		if refs.refusal != nil {
			return refs.refusal
		}
		first.partial = first.partial || page.feed.partial
		first.left = append(first.left, page.feed.left...)
		first.notes = append(first.notes, page.feed.notes...)
		repeated := visited[page.effective] && page.effective != next
		visited[page.effective] = true
		added := len(page.feed.left) > 0
		for _, item := range page.feed.Channel.Items {
			// An episode published between two requests moves items across
			// the page boundary, so the same item can be read twice.
			if e := item.scopePhotos(effective, page.effective); e != nil {
				return e
			}
			k := declared(&item)
			if n, ok := seen[k]; ok {
				if supplements[n]++; supplements[n] > maxItemSupplements {
					continue
				}
				known := first.Channel.Items[n]
				if e := first.Channel.Items[n].supplement(item); e != nil {
					return e
				}
				if first.Channel.Items[n] != known {
					added = true
					kept += first.Channel.Items[n].keptSize() - known.keptSize()
				}
				if kept > most {
					return errFeedCapacity
				}
				continue
			}
			if len(first.Channel.Items) >= budget.FeedItems {
				return errFeedCapacity
			}
			if kept += item.keptSize(); kept > most {
				return errFeedCapacity
			}
			seen[k] = len(first.Channel.Items)
			first.Channel.Items = append(first.Channel.Items, item)
		}
		// Something of this page is kept after all, so it counts like any other.
		if repeats > 0 && added {
			if size += page.size; size > budget.FeedBytes {
				return errFeedCapacity
			}
		}
		if repeated || repeats == maxRepeatedPages {
			// Some servers answer any page number with a page they have
			// already sent. What they link to next is not worth following.
			// Once or twice, new episodes may have moved the pages meanwhile.
			first.pages++
			first.partial = first.partial || page.feed.Channel.next != "" && !visited[page.feed.Channel.next]
			return nil
		}
		next = page.feed.Channel.next
	}
	return nil
}

// The validators of a feed cover its first page only. Once a day, and after a
// start, a paged feed is read without them, so that a correction on an older
// page is noticed too.
const olderPagesInterval = 24 * time.Hour

func (r *archiveRoots) olderPagesDue(podcast string, now time.Time) bool {
	last, ok := r.olderPagesRead.Load(podcast)
	return !ok || now.Sub(last.(time.Time)) >= olderPagesInterval || now.Before(last.(time.Time))
}
