package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Proposals are private, short-lived, session-scoped and never persisted or
// reflected into HTML. Bound memory independently of the size of the archive.
// A proposal is not an acquisition authority; applying it reuses the ordinary
// settings transaction and its generation check.
const filterPreviewTTL = 10 * time.Minute
const filterPreviewSlots = 16
const filterExamplePage = 50

type filterProposal struct {
	id, podcast, session        string
	generation                  uint64
	patternSummary, dateSummary string
	patterns                    []string
	cutoff                      *time.Time
	expires                     time.Time
}

type filterPreviewStore struct {
	mu        sync.Mutex
	proposals map[string]filterProposal
}

func (s *filterPreviewStore) expire(now time.Time) {
	for id, p := range s.proposals {
		if !now.Before(p.expires) {
			delete(s.proposals, id)
		}
	}
}

func (s *filterPreviewStore) put(p filterProposal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(time.Now())
	if s.proposals == nil {
		s.proposals = make(map[string]filterProposal)
	}
	// Only the latest proposal in a browser session is applicable.
	for id, old := range s.proposals {
		if old.session == p.session {
			delete(s.proposals, id)
		}
	}
	if len(s.proposals) >= filterPreviewSlots {
		var oldest filterProposal
		for _, old := range s.proposals {
			if oldest.id == "" || old.expires.Before(oldest.expires) {
				oldest = old
			}
		}
		delete(s.proposals, oldest.id)
	}
	s.proposals[p.id] = p
}

func (s *filterPreviewStore) get(id, podcast, session string, consume bool) (filterProposal, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(time.Now())
	p, ok := s.proposals[id]
	if !ok || session == "" || p.session != session || p.podcast != podcast {
		return filterProposal{}, false
	}
	if consume {
		delete(s.proposals, id)
	}
	return p, true
}

func proposedFilters(r *http.Request, m PodcastMeta) (filterProposal, error) {
	p := filterProposal{podcast: m.Slug, session: csrfToken(r), generation: m.Generation,
		patterns: slices.Clone(m.SkipPatterns), cutoff: m.DownloadAfter}
	generation, e := strconv.ParseUint(field(r, "generation"), 10, 64)
	if e != nil || generation != m.Generation || m.Deleting || p.session == "" {
		return p, errSettings
	}
	// Never interpret duplicated or missing controls as a different operation.
	for _, key := range []string{"date_mode", "date", "pattern_mode", "index", "pattern"} {
		if len(r.PostForm[key]) != 1 {
			return p, errSettings
		}
	}
	switch field(r, "date_mode") {
	case "keep":
		p.dateSummary = "Keep current cutoff"
	case "clear":
		p.dateSummary = "Remove cutoff"
		p.cutoff = nil
	case "set":
		date, e := time.Parse("2006-01-02", field(r, "date"))
		if e != nil {
			return p, errSettings
		}
		p.cutoff = &date
		p.dateSummary = "Set inclusive cutoff"
	default:
		return p, errSettings
	}
	pattern := field(r, "pattern")
	switch field(r, "pattern_mode") {
	case "keep":
		p.patternSummary = "Keep all private patterns"
		if pattern != "" {
			return p, errSettings
		}
	case "add":
		p.patternSummary = "Add private pattern"
		if pattern == "" {
			return p, errSettings
		}
		p.patterns = append(p.patterns, pattern)
	case "remove", "replace":
		i, e := strconv.Atoi(field(r, "index"))
		if e != nil || i < 0 || i >= len(p.patterns) {
			return p, errSettings
		}
		if field(r, "pattern_mode") == "remove" {
			if pattern != "" {
				return p, errSettings
			}
			p.patternSummary = fmt.Sprintf("Remove private pattern %d", i)
			p.patterns = slices.Delete(p.patterns, i, i+1)
		} else {
			if pattern == "" {
				return p, errSettings
			}
			p.patternSummary = fmt.Sprintf("Replace private pattern %d", i)
			p.patterns[i] = pattern
		}
	default:
		return p, errSettings
	}
	if !validFilters(p.patterns) {
		return p, errSettings
	}
	p.id, e = randomName("")
	p.expires = time.Now().Add(filterPreviewTTL)
	return p, e
}

type filterDecision string

const (
	filterAllowed  filterDecision = "Not excluded"
	filterExcluded filterDecision = "Excluded"
	filterUnknown  filterDecision = "Undetermined"
)

// Do not turn a filter preview into an oracle for protected publisher data.
// Date and safely disclosable text can prove a match. If a hidden field could
// change a negative result, report uncertainty instead of matching its bytes.
func previewFilterDecision(patterns []*regexp.Regexp, cutoff *time.Time, date time.Time, title, description string, titleKnown, descriptionKnown bool) filterDecision {
	if titleKnown && descriptionKnown {
		if excludedByAcquisitionFilters(patterns, cutoff, title, description, date) {
			return filterExcluded
		}
		return filterAllowed
	}
	if beforeAcquisitionCutoff(cutoff, date) {
		return filterExcluded
	}
	for _, pattern := range patterns {
		if titleKnown && pattern.MatchString(title) || descriptionKnown && pattern.MatchString(description) {
			return filterExcluded
		}
	}
	if len(patterns) != 0 {
		return filterUnknown
	}
	return filterAllowed
}

type filterPreviewRow struct {
	ID, Title, Phase, Availability string
	Date                           time.Time
	Before, After                  filterDecision
}

type filterPreviewCounts struct {
	Total, Before, After, BeforeUnknown, AfterUnknown, NewlyExcluded, NewlyAllowed int
	Retained, RetainedExcluded, NotRetainedExcluded, Undated, Unavailable          int
}

type filterPreviewView struct {
	CSRF, Proposal, Next               string
	PatternSummary, DateSummary, Error string
	Meta                               PodcastMeta
	Indices                            []int
	ProposedCutoff                     *time.Time
	ProposedPatterns                   int
	Counts                             filterPreviewCounts
	Rows                               []filterPreviewRow
	Observed                           time.Time
}

var errPreviewChanged = errors.New("catalogue changed during filter preview")

// A read is divided into small cursor pages. Use the existing disclosure
// epoch: verification/retry/timestamp-only writes do not affect the fields
// selected here; all other writes (including trigger/FK actions) invalidate
// the view. Build the private evidence index outside catalogue admission.
// No page or count is returned on a changed or incomplete capture.
func readFilterPreview(ctx context.Context, c *catalogue, p filterProposal, after string) (filterPreviewView, error) {
	var v filterPreviewView
	if after != "" && !validRootBinding(after) {
		return v, errSettings
	}
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	release := c.beginOPMLCapture()
	defer release()
	var epoch *byte
	started := false
	read := func(fn func(*sql.Conn) error) error {
		return c.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(conn *sql.Conn) error {
			if started && epoch != c.opmlEpoch {
				return errPreviewChanged
			}
			started, epoch = true, c.opmlEpoch
			return fn(conn)
		})
	}
	var m PodcastMeta
	var version int
	var compact bool
	if e := read(func(conn *sql.Conn) error {
		var e error
		m, e = catalogueMeta(ctx, conn, p.podcast)
		if e != nil {
			return e
		}
		if m.Generation != p.generation || m.Deleting {
			return errPreviewChanged
		}
		version, e = catalogueMetadataPolicy(ctx, conn, p.podcast, &m)
		if e != nil || version == 0 {
			return e
		}
		if version < 4 {
			return errCatalogue
		}
		return conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, p.podcast).Scan(&compact)
	}); e != nil {
		return v, e
	}
	if version >= 4 {
		b := newMetadataBuilder(ctx, m.descriptiveMetadata)
		defer b.close()
		add := func(raw string, guid bool) bool {
			return collectMetadataLocator(&m, raw, guid, b.secret, func(s string) bool { return b.add(s, true) })
		}
		complete := add(m.FeedURL, false) && add(m.ImageURL, false)
		cursor := ""
		for complete {
			var page []nativeLocatorEvidence
			if e := read(func(conn *sql.Conn) error {
				var e error
				page, e = nativeEvidencePage(ctx, conn, p.podcast, cursor, compact, 64)
				return e
			}); e != nil {
				return v, e
			}
			for _, item := range page {
				if !add(item.value, item.guid) {
					complete = false
					break
				}
				cursor = item.value
			}
			if len(page) < 64 {
				break
			}
		}
		if b.err != nil {
			return v, b.err
		}
		if complete {
			if e := b.finish(&m); e != nil {
				return v, e
			}
		}
	}
	v.Meta = publicMeta(m)
	v.ProposedCutoff, v.ProposedPatterns = p.cutoff, len(p.patterns)
	v.PatternSummary, v.DateSummary = p.patternSummary, p.dateSummary
	old, proposed := CompileSkipPatterns(m.SkipPatterns), CompileSkipPatterns(p.patterns)
	cursor := ""
	for {
		type observation struct{ id, title, description, date, phase, availability string }
		var page []observation
		if e := read(func(conn *sql.Conn) error {
			rows, e := conn.QueryContext(ctx, `SELECT episode_id,title,description,coalesce(published,''),phase,availability FROM episodes WHERE podcast_id=? AND episode_id>? ORDER BY episode_id LIMIT 64`, p.podcast, cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var o observation
				if e = rows.Scan(&o.id, &o.title, &o.description, &o.date, &o.phase, &o.availability); e != nil {
					return e
				}
				page = append(page, o)
			}
			return rows.Err()
		}); e != nil {
			return filterPreviewView{}, e
		}
		for _, o := range page {
			if e := ctx.Err(); e != nil {
				return filterPreviewView{}, e
			}
			cursor = o.id
			date, _ := time.Parse(time.RFC3339Nano, o.date)
			title := publicTextContext(ctx, &m, o.title, "\x00")
			description := publicTextContext(ctx, &m, o.description, "\x00")
			titleKnown, descriptionKnown := title != "\x00", description != "\x00"
			before := previewFilterDecision(old, m.DownloadAfter, date, o.title, o.description, titleKnown, descriptionKnown)
			result := previewFilterDecision(proposed, p.cutoff, date, o.title, o.description, titleKnown, descriptionKnown)
			counts := &v.Counts
			counts.Total++
			if date.IsZero() {
				counts.Undated++
			}
			if o.availability != "present" {
				counts.Unavailable++
			}
			if o.phase == "archived" {
				counts.Retained++
			}
			if before == filterExcluded {
				counts.Before++
			}
			if before == filterUnknown {
				counts.BeforeUnknown++
			}
			if result == filterUnknown {
				counts.AfterUnknown++
			}
			if result == filterExcluded {
				counts.After++
				if o.phase == "archived" {
					counts.RetainedExcluded++
				} else {
					counts.NotRetainedExcluded++
				}
			}
			if before == filterAllowed && result == filterExcluded {
				counts.NewlyExcluded++
			}
			if before == filterExcluded && result == filterAllowed {
				counts.NewlyAllowed++
			}
			if o.id > after && (before != filterAllowed || result != filterAllowed) {
				if len(v.Rows) < filterExamplePage {
					if title == "\x00" || title == "" {
						title = "Episode"
					}
					v.Rows = append(v.Rows, filterPreviewRow{ID: o.id, Title: title, Phase: o.phase, Availability: o.availability, Date: date, Before: before, After: result})
				} else if v.Next == "" {
					v.Next = v.Rows[len(v.Rows)-1].ID
				}
			}
		}
		if len(page) < 64 {
			break
		}
	}
	if e := read(func(*sql.Conn) error { return ctx.Err() }); e != nil {
		return filterPreviewView{}, e
	}
	v.Observed = time.Now().UTC()
	return v, nil
}

func (app *App) handleFilterPreview(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	// Unlike mutation resolution, preview must not interrupt RSS assembly.
	id, e := resolveCatalogue(r.Context(), app.Roots.catalogue, r.PathValue("slug"))
	if e != nil {
		http.Error(w, "archive unavailable", http.StatusServiceUnavailable)
		return
	}
	m, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, id)
	if e != nil || m.Deleting {
		http.Error(w, "archive unavailable", http.StatusConflict)
		return
	}
	if r.Method != http.MethodPost {
		v := filterPreviewView{CSRF: csrfToken(r), Meta: publicMeta(m)}
		for i := range m.SkipPatterns {
			v.Indices = append(v.Indices, i)
		}
		app.render(w, r, "filter_preview.html", v)
		return
	}
	var p filterProposal
	continuation := len(r.PostForm["proposal"]) != 0
	if len(r.PostForm["proposal"]) > 1 || len(r.PostForm["after"]) > 1 || continuation && (!validRootBinding(field(r, "proposal")) || !validRootBinding(field(r, "after"))) || !continuation && len(r.PostForm["after"]) != 0 {
		http.Error(w, "invalid preview continuation", http.StatusBadRequest)
		return
	}
	if continuation {
		var ok bool
		p, ok = app.filterPreviews.get(field(r, "proposal"), id, csrfToken(r), false)
		if !ok {
			http.Error(w, "preview expired; start a new preview", http.StatusConflict)
			return
		}
	} else {
		p, e = proposedFilters(r, m)
		if e != nil {
			v := filterPreviewView{CSRF: csrfToken(r), Meta: publicMeta(m), Error: "Invalid date, pattern, selection or changed settings. Check the current settings and regular expression; private input was not retained."}
			for i := range m.SkipPatterns {
				v.Indices = append(v.Indices, i)
			}
			app.renderStatus(w, r, http.StatusBadRequest, "filter_preview.html", v)
			return
		}
	}
	v, e := readFilterPreview(r.Context(), app.Roots.catalogue, p, field(r, "after"))
	if e != nil {
		if errors.Is(e, errPreviewChanged) || errors.Is(e, errWriterBusy) {
			http.Error(w, "catalogue changed or busy; retry the preview", http.StatusConflict)
		} else {
			http.Error(w, "complete preview unavailable; retry", http.StatusServiceUnavailable)
		}
		return
	}
	if !continuation {
		app.filterPreviews.put(p)
	}
	v.CSRF, v.Proposal = csrfToken(r), p.id
	app.render(w, r, "filter_preview.html", v)
}

func (app *App) handleApplyFilterPreview(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	id, e := resolveCatalogue(r.Context(), app.Roots.catalogue, r.PathValue("slug"))
	if e != nil {
		http.Error(w, "archive unavailable", http.StatusServiceUnavailable)
		return
	}
	p, ok := app.filterPreviews.get(field(r, "proposal"), id, csrfToken(r), true)
	if !ok {
		http.Error(w, "preview expired; start a new preview", http.StatusConflict)
		return
	}
	app.edit(w, r, func(m *PodcastMeta) bool {
		if m.Generation != p.generation {
			return false
		}
		m.SkipPatterns, m.DownloadAfter = slices.Clone(p.patterns), p.cutoff
		return true
	})
}
