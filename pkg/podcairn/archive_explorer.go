package podcairn

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const explorerPageSize = 50

type explorerFilters struct {
	Query, Archive, From, To, Sort, Phase, Integrity, Material, Hold, RSS, Subscription, After, Label string
	from, to                                                                                          time.Time
}

// Only the documented vocabulary is accepted; no request strings enter SQL.
// A cursor contains only the stable local episode ID, not a publisher label or
// sort value that could become confidential as more evidence arrives.
func parseExplorer(values url.Values) (explorerFilters, error) {
	var f explorerFilters
	fields := map[string]*string{"q": &f.Query, "archive": &f.Archive, "from": &f.From, "to": &f.To, "sort": &f.Sort, "phase": &f.Phase, "integrity": &f.Integrity, "material": &f.Material, "hold": &f.Hold, "rss": &f.RSS, "subscription": &f.Subscription, "after": &f.After, "label": &f.Label}
	for k, v := range values {
		p, ok := fields[k]
		if !ok || len(v) != 1 {
			return f, errSettings
		}
		*p = v[0]
	}
	if len(f.Query) > 256 || !utf8.ValidString(f.Query) || strings.ContainsAny(f.Query, "\r\n\x00") {
		return f, errSettings
	}
	f.Query = strings.TrimSpace(f.Query)
	if f.Archive != "" && (!strings.HasPrefix(f.Archive, "p-") || !validRootBinding(strings.TrimPrefix(f.Archive, "p-"))) {
		return f, errSettings
	}
	if !validLabelFilter(f.Label) {
		return f, errSettings
	}
	if f.After != "" && !validRootBinding(f.After) {
		return f, errSettings
	}
	for _, v := range []struct {
		value   string
		choices []string
	}{
		{f.Sort, []string{"", "date", "title", "size", "status"}},
		{f.Phase, []string{"", "pending", "skipped", "acquiring", "prepared", "archived", "held"}},
		{f.Integrity, []string{"", "Missing", "Damaged", "Unreadable", "Ambiguous", "Held", "Skipped", "Pending", "Unchecked", "Stale", "Verified"}},
		{f.Material, []string{"", "incomplete", "retained", "not-recorded"}},
		{f.Hold, []string{"", "held", "not-held"}},
		{f.RSS, []string{"", "eligible", "ineligible", "disabled"}},
		{f.Subscription, []string{"", "active", "paused", "retired", "deleting"}},
	} {
		found := false
		for _, option := range v.choices {
			found = found || v.value == option
		}
		if !found {
			return f, errSettings
		}
	}
	var e error
	if f.From != "" {
		f.from, e = time.Parse("2006-01-02", f.From)
		if e != nil {
			return f, errSettings
		}
	}
	if f.To != "" {
		f.to, e = time.Parse("2006-01-02", f.To)
		if e != nil {
			return f, errSettings
		}
		f.to = f.to.AddDate(0, 0, 1)
	}
	if !f.from.IsZero() && !f.to.IsZero() && !f.from.Before(f.to) {
		return f, errSettings
	}
	if f.Sort == "" {
		f.Sort = "date"
	}
	return f, nil
}
func (f explorerFilters) values() url.Values {
	v := url.Values{}
	for k, s := range map[string]string{"q": f.Query, "archive": f.Archive, "from": f.From, "to": f.To, "sort": f.Sort, "phase": f.Phase, "integrity": f.Integrity, "material": f.Material, "hold": f.Hold, "rss": f.RSS, "subscription": f.Subscription, "after": f.After, "label": f.Label} {
		if s != "" {
			v.Set(k, s)
		}
	}
	return v
}
func (f explorerFilters) link() string { return "/explorer?" + f.values().Encode() }

type explorerRow struct {
	ID, Archive, Podcast, Title, Phase, Integrity, Material, Hold, RSS, Subscription, Detail string
	Published                                                                                time.Time
	Size                                                                                     int64
}
type rawExplorerRow struct {
	row                                                 explorerRow
	title, author, publisher, description, name, format string
	rssEnabled, rssEligible, held, incomplete, retained bool
}
type explorerView struct {
	liveView
	CSRF, Next, First, Scope string
	Filters                  explorerFilters
	Total, Before, Last      int
	Rows                     []explorerRow
	Labels                   []labelOption
}

// A download in progress holds the podcast or the episode for a moment. That is
// no reason to look at an episode, and it does not end what private RSS offers.
const explorerHeldSQL = `(e.phase='held' OR e.error_code IS NOT NULL OR coalesce(p.held_reason,'ancillary-fetch')!='ancillary-fetch' OR (i.held_reason IS NOT NULL AND i.held_reason NOT IN ` + mediaProtectionStatesSQL + `))`

// Derive a separate companion axis. An absence of recorded assets is never
// advertised as a complete companion inventory. Include failed declarations,
// overflow, integrity and recovery evidence, including unmatched corrections.
const explorerIncompleteSQL = `EXISTS(SELECT 1 FROM companion_assets a WHERE a.podcast_id=e.podcast_id AND a.episode_id=e.episode_id AND (a.state!='retained' OR NOT (`
const explorerDeclarationsIncompleteSQL = `EXISTS(SELECT 1 FROM companion_assets da INDEXED BY companion_rss JOIN companion_declarations d INDEXED BY companion_declaration_current ON d.current_id=da.asset_id WHERE da.podcast_id=e.podcast_id AND da.episode_id=e.episode_id AND ((d.source_generation=p.source_generation AND d.generation=p.generation AND d.retry_at>0) OR (d.kind='wavpack-correction' AND NOT EXISTS(SELECT 1 FROM wavpack_correction_bindings b JOIN companion_versions v ON v.declaration_id=b.declaration_id AND v.source_generation=b.source_generation AND v.asset_id=d.current_id JOIN wavpack_correction_proofs c ON c.asset_id=v.asset_id JOIN wavpack_base_proofs w ON w.episode_id=e.episode_id AND w.sha256=e.final_sha256 AND w.source_generation=b.source_generation AND w.locator=b.base_locator AND w.envelope=c.envelope WHERE b.declaration_id=d.declaration_id AND b.source_generation=d.source_generation AND e.phase='archived' AND e.format='wv'))))`

func readExplorerRows(ctx context.Context, s *managementCapture, id, after, exact string, now time.Time, withText, withState bool) (out []rawExplorerRow, result error) {
	result = s.read(ctx, func(q *sql.Conn) error {
		// Read descriptions only when search needs them. Keep one bounded page of
		// native rows, and perform potentially expensive text qualification outside
		// catalogue admission. Sort keys are derived ONLY from presented labels.
		description := "''"
		if withText {
			description = publisherDisplayDescriptionSQL
		}
		args := []any{catalogueDeadline(now.Add(-s.c.freshness())), now.UnixMilli(), id}
		integrity := integrityBucket() + `,coalesce(e.format,''),coalesce(n.exact_name,'')`
		state := `EXISTS(SELECT 1 FROM rss_global) AND EXISTS(SELECT 1 FROM rss_podcasts rp WHERE rp.podcast_id=p.podcast_id),(n.episode_id IS NOT NULL AND ` + rssOpenScopeSQL + ` AND ` + rssEpisodeSQL + `),(` + explorerHeldSQL + ` OR ` + undeliveredOriginalSQL + `),(` + explorerIncompleteSQL + companionIntegritySQL("a") + `))) OR ` + explorerDeclarationsIncompleteSQL + ` OR EXISTS(SELECT 1 FROM companion_overflow o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id) OR EXISTS(SELECT 1 FROM companion_file_intents f JOIN companion_declarations d ON d.declaration_id=f.declaration_id WHERE f.podcast_id=e.podcast_id AND d.podcast_id=e.podcast_id AND d.episode_id=e.episode_id) OR EXISTS(SELECT 1 FROM companion_file_repairs f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE f.podcast_id=e.podcast_id AND a.podcast_id=e.podcast_id AND a.episode_id=e.episode_id)),EXISTS(SELECT 1 FROM companion_assets a WHERE a.podcast_id=e.podcast_id AND a.episode_id=e.episode_id AND a.state='retained')`
		if !withState {
			// Without the evidence columns a row costs a fraction, which a
			// scan of every episode needs. See explorerFilters.needsState.
			integrity, state, args = `'','',''`, `0,0,0,0,0`, args[2:]
		}
		query := `SELECT e.episode_id,` + publisherDisplayTitleSQL + `,e.author,e.publisher,` + description + `,e.published,e.published_subms,e.phase,coalesce(e.final_size,0),` + integrity + `,` + state + ` FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN intents i ON i.episode_id=e.episode_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=?`
		if exact != "" {
			query += ` AND e.episode_id=?`
			args = append(args, exact)
		} else {
			query += ` AND e.episode_id>? ORDER BY e.episode_id LIMIT ?`
			args = append(args, after, explorerScanPage(withState))
		}
		rows, e := q.QueryContext(ctx, query, args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var r rawExplorerRow
			var date publicationDate
			if e = rows.Scan(&r.row.ID, &r.title, &r.author, &r.publisher, &r.description, &date.ms, &date.subms, &r.row.Phase, &r.row.Size, &r.row.Integrity, &r.format, &r.name, &r.rssEnabled, &r.rssEligible, &r.held, &r.incomplete, &r.retained); e != nil {
				return e
			}
			r.row.Published = date.Time()
			out = append(out, r)
		}
		return rows.Err()
	})
	return
}
func subscriptionState(m PodcastMeta) string {
	switch {
	case m.Deleting:
		return "deleting"
	case m.Retired:
		return "retired"
	case m.Paused:
		return "paused"
	default:
		return "active"
	}
}
func projectExplorerRow(ctx context.Context, m *PodcastMeta, presented PodcastMeta, raw rawExplorerRow) (r explorerRow) {
	r = raw.row
	r.Archive = presented.Slug
	r.Podcast = presented.Title
	r.Title = episodeLabel(m, &EpisodeEntry{Title: raw.title})
	r.Subscription = subscriptionState(*m)
	r.setState(raw)
	return
}

// setState derives the presented evidence of one episode.
// From is the position of the first row in the whole result.
func (v explorerView) From() int { return v.Before + 1 }

func (r *explorerRow) setState(raw rawExplorerRow) {
	r.Integrity = raw.row.Integrity
	r.Material = "not-recorded"
	if raw.incomplete {
		r.Material = "incomplete"
	} else if raw.retained {
		r.Material = "retained"
	}
	r.Hold = "not-held"
	if raw.held || r.Integrity == "Held" || r.Integrity == "Ambiguous" {
		r.Hold = "held"
	}
	r.RSS = "ineligible"
	if !raw.rssEnabled {
		r.RSS = "disabled"
	} else if raw.rssEligible && validQualifiedMedia(raw.format, raw.name) {
		r.RSS = "eligible"
	}
}

// explorerScanPage bounds how long one read holds the catalogue.
func explorerScanPage(withState bool) int {
	if withState {
		return 64
	}
	return 512
}

// needsState reports whether choosing or sorting rows depends on recorded
// evidence, which is expensive to derive for every episode of an archive.
func (f explorerFilters) needsState() bool {
	return f.Integrity != "" || f.Material != "" || f.Hold != "" || f.RSS != "" || f.Sort == "status"
}
func matchesExplorer(ctx context.Context, f explorerFilters, m *PodcastMeta, presented PodcastMeta, raw rawExplorerRow, r explorerRow) bool {
	for _, v := range [][2]string{{f.Phase, r.Phase}, {f.Integrity, r.Integrity}, {f.Material, r.Material}, {f.Hold, r.Hold}, {f.RSS, r.RSS}, {f.Subscription, r.Subscription}} {
		if v[0] != "" && v[0] != v[1] {
			return false
		}
	}
	if !f.from.IsZero() && (r.Published.IsZero() || r.Published.Before(f.from)) || !f.to.IsZero() && (r.Published.IsZero() || !r.Published.Before(f.to)) {
		return false
	}
	if f.Query == "" {
		return true
	}
	search := strings.ToLower(f.Query)
	for _, text := range []string{r.Title, r.Podcast, presented.Author, presented.Description, publicTextContext(ctx, m, raw.author, ""), publicTextContext(ctx, m, raw.publisher, "")} {
		if strings.Contains(strings.ToLower(text), search) {
			return true
		}
	}
	return strings.Contains(strings.ToLower(inspectionNote(ctx, m, []byte(raw.description))), search)
}
func compareExplorer(a, b explorerRow, order string) int {
	var c int
	switch order {
	case "title":
		c = cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	case "size":
		c = cmp.Compare(b.Size, a.Size)
	case "status":
		c = cmp.Compare(a.Integrity, b.Integrity)
	default:
		// Match the catalogue's integer chronology and opaque-ID tie-break.
		if a.Published.IsZero() != b.Published.IsZero() {
			if a.Published.IsZero() {
				return 1
			}
			return -1
		}
		c = cmp.Compare(b.Published.UnixMilli(), a.Published.UnixMilli())
	}
	if c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// A global safe-text sort cannot sort on the raw database title. Select the
// best page-sized working set in a streaming pass. Count only the same safe
// projections that are eligible for display. No unbounded result slice or
// arbitrary total catalogue limit. A concurrent write repeats the pass in
// one piece instead of mixing counts or using stale disclosure evidence.
func readArchiveExplorer(ctx context.Context, c *catalogue, f explorerFilters) (explorerView, error) {
	var scopeID string
	if f.Archive != "" {
		id, e := resolveCatalogue(ctx, c, f.Archive)
		if e != nil {
			return explorerView{}, e
		}
		scopeID = id
	}
	return captureStable(ctx, c, func(ctx context.Context, s *managementCapture) (explorerView, error) {
		return captureArchiveExplorer(ctx, s, f, scopeID)
	})
}

func captureArchiveExplorer(ctx context.Context, s *managementCapture, f explorerFilters, scopeID string) (explorerView, error) {
	v := explorerView{Filters: f, liveView: newLiveView(false), Scope: "All archives"}
	var labelErr error
	v.Labels, labelErr = labelOptions(ctx, s, f.Label)
	if labelErr != nil {
		return v, labelErr
	}
	first := f
	first.After = ""
	v.First = first.link()
	var anchor explorerRow
	var anchorArchive string
	var anchorMeta, anchorPresented PodcastMeta
	// Retain at most the anchor archive's evidence until this request ends.
	// Its epoch is checked by every later read, and it is not cached across
	// requests or reused for another archive.
	anchorCtx, closeAnchor := withMetadataScope(ctx)
	defer closeAnchor()
	if f.After != "" {
		var id string
		if e := s.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT podcast_id FROM episodes WHERE episode_id=?`, f.After).Scan(&id)
		}); e != nil {
			return v, e
		}
		if scopeID != "" && id != scopeID {
			return v, errSettings
		}
		anchorArchive = id
		m, e := s.metadata(anchorCtx, id)
		if e != nil {
			return v, e
		}
		rows, e := readExplorerRows(anchorCtx, s, id, "", f.After, v.Observed, f.Query != "", f.needsState())
		if e != nil {
			return v, e
		}
		if len(rows) != 1 {
			return v, errManagementChanged
		}
		presented := publicMeta(m)
		if f.Query != "" {
			presented.Description = inspectionNote(anchorCtx, &m, []byte(m.Description))
		}
		anchor = projectExplorerRow(anchorCtx, &m, presented, rows[0])
		// The last episode of the previous page only marks a position. It need
		// not match the filters any more, for example after its download.
		anchorMeta, anchorPresented = m, presented
	}
	scan := func(id string) error {
		match, e := labelMatch(ctx, s, id, f.Label)
		if e != nil {
			return e
		}
		if !match {
			return nil
		}
		ctx, closeMetadata := withMetadataScope(ctx)
		defer closeMetadata()
		m, presented := anchorMeta, anchorPresented
		if id != anchorArchive {
			m, e = s.metadata(ctx, id)
			if e != nil {
				return e
			}
			presented = publicMeta(m)
			if f.Query != "" {
				presented.Description = inspectionNote(ctx, &m, []byte(m.Description))
			}
		}
		if scopeID != "" {
			v.Scope = presented.Title
		}
		if f.Subscription != "" && subscriptionState(m) != f.Subscription {
			return nil
		}
		cursor := ""
		for {
			raw, e := readExplorerRows(ctx, s, id, cursor, "", v.Observed, f.Query != "", f.needsState())
			if e != nil {
				return e
			}
			for _, ob := range raw {
				if e = ctx.Err(); e != nil {
					return e
				}
				cursor = ob.row.ID
				r := projectExplorerRow(ctx, &m, presented, ob)
				if !matchesExplorer(ctx, f, &m, presented, ob, r) {
					continue
				}
				v.Total++
				if f.After != "" && compareExplorer(r, anchor, f.Sort) <= 0 {
					v.Before++
					continue
				}
				i := sort.Search(len(v.Rows), func(i int) bool { return compareExplorer(v.Rows[i], r, f.Sort) >= 0 })
				if i > explorerPageSize {
					continue
				}
				v.Rows = append(v.Rows, explorerRow{})
				copy(v.Rows[i+1:], v.Rows[i:])
				v.Rows[i] = r
				if len(v.Rows) > explorerPageSize+1 {
					v.Rows = v.Rows[:explorerPageSize+1]
				}
			}
			if len(raw) < explorerScanPage(f.needsState()) {
				return nil
			}
		}
	}
	if scopeID != "" {
		if e := scan(scopeID); e != nil {
			return explorerView{}, e
		}
	} else {
		cursor := ""
		for {
			var ids []string
			if e := s.read(ctx, func(q *sql.Conn) error {
				var e error
				ids, e = labelIDPage(ctx, q, cursor, f.Label, subscriptionPageSize)
				return e
			}); e != nil {
				return explorerView{}, e
			}
			for _, id := range ids {
				if e := scan(id); e != nil {
					return explorerView{}, e
				}
				cursor = id
			}
			if len(ids) < subscriptionPageSize {
				break
			}
		}
	}
	more := len(v.Rows) > explorerPageSize
	if more {
		v.Rows = v.Rows[:explorerPageSize]
	}
	for i := range v.Rows {
		if f.needsState() {
			break
		}
		id := strings.TrimPrefix(v.Rows[i].Archive, "p-")
		rows, e := readExplorerRows(ctx, s, id, "", v.Rows[i].ID, v.Observed, false, true)
		if e != nil {
			return explorerView{}, e
		}
		if len(rows) != 1 {
			return explorerView{}, errManagementChanged
		}
		v.Rows[i].setState(rows[0])
	}
	if e := s.check(ctx); e != nil {
		return explorerView{}, e
	}
	if more {
		next := f
		next.After = v.Rows[len(v.Rows)-1].ID
		v.Next = next.link()
	}
	v.Last = v.Before + len(v.Rows)
	for i := range v.Rows {
		r := &v.Rows[i]
		r.Detail = "/podcasts/" + r.Archive + "/episode/" + r.ID + "?" + url.Values{"return": {f.values().Encode()}}.Encode()
	}
	return v, nil
}
func (app *App) handleArchiveExplorer(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	values, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		http.Error(w, "These filters can’t be used. Start again from the unfiltered list.", 400)
		return
	}
	f, e := parseExplorer(values)
	if e != nil {
		http.Error(w, "These filters can’t be used. Start again from the unfiltered list.", 400)
		return
	}
	v, e := readArchiveExplorer(r.Context(), app.Roots.catalogue, f)
	if e != nil {
		switch {
		case errors.Is(e, errManagementChanged), errors.Is(e, sql.ErrNoRows):
			app.changedPage(w, r, "The list changed so much that this page of it no longer exists.")
		case errors.Is(e, errArchiveNotFound):
			http.NotFound(w, r)
		case errors.Is(e, errSettings):
			http.Error(w, "These filters can’t be used. Start again from the unfiltered list.", 400)
		default:
			app.unavailablePage(w, r, "The list could not be read.")
		}
		return
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "explorer.html", v)
}
