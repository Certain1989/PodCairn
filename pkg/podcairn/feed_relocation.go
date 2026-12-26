package podcairn

import (
	"context"
	"database/sql"
	"encoding/xml"
	"strings"
)

type relocationHint struct{ status, target string }

// A publisher declaration is retained as private evidence, never automatic
// authority. Only literal HTTPS references with a valid inherited base can
// become prospective choices. Conflicting declarations stay unresolved.
func (h *relocationHint) observe(el publisherElement, scope feedBase) {
	literal := el
	literal.Attr = nil
	for _, a := range el.Attr {
		if a.Name != (xml.Name{Space: xmlNamespaceURI, Local: "base"}) {
			h.status, h.target = "invalid", ""
			return
		}
	}
	raw, ok := publisherLiteral(literal)
	loc := scope.link(strings.TrimSpace(raw))
	if !ok || !validNewLocator(loc) {
		if h.status != "conflicting" {
			h.status, h.target = "invalid", ""
		}
		return
	}
	switch h.status {
	case "":
		h.status, h.target = "publisher", loc
	case "publisher":
		if h.target != loc {
			h.status, h.target = "conflicting", ""
		}
	default:
		h.status, h.target = "conflicting", ""
	}
}
func feedRelocationHint(feed *RSSFeed, requested, effective string) relocationHint {
	h := feed.Channel.relocation
	r := feed.redirectRefs
	if r == nil || !r.redirectPermanent && !r.redirectTemporary {
		return h
	}
	if r.redirectTemporary && r.redirectPermanent {
		return relocationHint{status: "mixed"}
	}
	if r.redirectTemporary {
		if h.status == "publisher" {
			return relocationHint{"temporary-publisher", h.target}
		}
		if h.status != "" {
			return h
		}
		return relocationHint{status: "temporary"}
	}
	if !validNewLocator(effective) || effective == requested || r.incomplete {
		return relocationHint{status: "invalid"}
	}
	if h.status == "" {
		return relocationHint{"permanent", effective}
	}
	if h.status == "publisher" && h.target == effective {
		return relocationHint{"consistent", effective}
	}
	return relocationHint{status: "conflicting"}
}
func storeRelocationHint(ctx context.Context, tx *sql.Tx, podcast string, source, generation int64, h relocationHint) error {
	if h.status == "" {
		_, e := tx.ExecContext(ctx, `DELETE FROM publisher_relocation_hints WHERE podcast_id=?`, podcast)
		return e
	}
	if h.target != "" {
		if e := retainLocatorRole(ctx, tx, podcast, map[string]bool{h.target: true}, locatorRoleFeed); e != nil {
			return e
		}
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO publisher_relocation_hints(podcast_id,source_generation,generation,status,target) VALUES(?,?,?,?,?) ON CONFLICT(podcast_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,status=excluded.status,target=excluded.target WHERE source_generation!=excluded.source_generation OR generation!=excluded.generation OR status!=excluded.status OR target IS NOT excluded.target`, podcast, source, generation, h.status, dbText(h.target))
	return e
}
func currentRelocationHint(ctx context.Context, q catalogueQuery, podcast string, p feedControl) (relocationHint, error) {
	var h relocationHint
	e := q.QueryRowContext(ctx, `SELECT coalesce((SELECT status FROM publisher_relocation_hints WHERE podcast_id=?1 AND source_generation=?2 AND generation=?3),''),coalesce((SELECT target FROM publisher_relocation_hints WHERE podcast_id=?1 AND source_generation=?2 AND generation=?3),'')`, podcast, p.source, p.generation).Scan(&h.status, &h.target)
	return h, e
}
func relocationMessage(status string) string {
	switch status {
	case "permanent":
		return "The feed has moved: its old address leads to a new one for good."
	case "temporary":
		return "The feed’s address leads to another one for the time being. There is nothing to change."
	case "temporary-publisher":
		return "The publisher names a new feed address. The old one also redirects for the time being."
	case "mixed":
		return "The feed’s address leads to another one, partly for good and partly for the time being, so PodCairn suggests no change."
	case "publisher":
		return "The publisher names a new feed address."
	case "consistent":
		return "The feed has moved: the publisher names the same new address that the old one leads to."
	case "conflicting":
		return "The feed gives conflicting new addresses, so PodCairn suggests none."
	case "invalid":
		return "The feed names a new address that PodCairn can’t use."
	}
	return ""
}
