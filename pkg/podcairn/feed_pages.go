package podcairn

import (
	"context"
	"encoding/xml"
	"errors"
	"strings"
	"time"
)

const atomNS = "http://www.w3.org/2005/Atom"

// maxFeedPages bounds one paged feed (RFC 5005). The configured feed size and
// item limits apply to all pages together, not to each one.
const maxFeedPages = 5000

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
	seen := map[declaration]bool{}
	for i := range first.Channel.Items {
		seen[declared(&first.Channel.Items[i])] = true
	}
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
		size += page.size
		if size > budget.FeedBytes || len(page.feed.Channel.Items) > budget.FeedItems-len(first.Channel.Items) {
			return errFeedCapacity
		}
		for _, refs := range []*feedReferenceEvidence{address, page.redirects} {
			for raw, kind := range refs.refs {
				first.redirectRefs.add(raw, kind)
			}
			first.redirectRefs.incomplete = first.redirectRefs.incomplete || refs.incomplete
		}
		refs := first.privateRefs
		refs.byteLimit = min(refs.byteLimit+page.feed.privateRefs.byteLimit, 4*budget.FeedBytes)
		for raw, kind := range page.feed.privateRefs.refs {
			// Relative references belong to the page that declared them.
			refs.protect(page.effective, raw, kind)
		}
		refs.incomplete = refs.incomplete || page.feed.privateRefs.incomplete
		if refs.markup.total += page.feed.privateRefs.markup.total; refs.markup.total > 4*budget.FeedBytes {
			return errFeedCapacity
		}
		if refs.refusal != nil {
			return refs.refusal
		}
		first.partial, first.omitted = first.partial || page.feed.partial, first.omitted+page.feed.omitted
		first.left = append(first.left, page.feed.left...)
		first.notes = append(first.notes, page.feed.notes...)
		repeated := visited[page.effective] && page.effective != next
		visited[page.effective] = true
		added := 0
		for _, item := range page.feed.Channel.Items {
			// An episode published between two requests moves items across
			// the page boundary, so the same item can be read twice.
			k := declared(&item)
			if seen[k] {
				continue
			}
			seen[k] = true
			first.Channel.Items = append(first.Channel.Items, item)
			added++
		}
		if repeated || added == 0 {
			// Some servers answer any page number with a page they have
			// already sent. What they link to next is not worth following.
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
