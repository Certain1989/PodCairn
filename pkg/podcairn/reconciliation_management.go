package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const reconciliationPageSize = 50
const reconciliationPreviewLimit = 8
const reconciliationTimeout = 2 * time.Minute

type reconciliationRow struct {
	ID, LocalID, Evidence string
	Position              int
	Date                  time.Time
	Distinct              bool
}
type reconciliationPreview struct {
	session, podcast, locator, effective              string
	scope                                             feedScope
	confirmation                                      reconciliationConfirmation
	expires                                           time.Time
	rows                                              []reconciliationRow
	Known, Proposed, Ambiguous, New, Absent, Deferred int
	Rotating, Bulk                                    bool
	// ShowIdentity compares the podcast:guid of the accepted and the
	// prospective feed: "same", "different" or "undeclared". It is
	// corroboration for the operator, never authority for a mapping.
	ShowIdentity string
}
type reconciliationStore struct {
	busy    atomic.Bool
	mu      sync.Mutex
	entries map[string]reconciliationPreview
}

func (s *reconciliationStore) expire(now time.Time) {
	for k, v := range s.entries {
		if !now.Before(v.expires) {
			delete(s.entries, k)
		}
	}
}
func (s *reconciliationStore) put(p reconciliationPreview) (string, error) {
	token, err := randomName("")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(time.Now())
	if s.entries == nil {
		s.entries = make(map[string]reconciliationPreview)
	}
	for k, v := range s.entries {
		if v.podcast == p.podcast && v.session == p.session {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= reconciliationPreviewLimit {
		return "", errWriterBusy
	}
	p.expires = time.Now().Add(confirmationTTL)
	s.entries[token] = p
	return token, nil
}
func (s *reconciliationStore) get(session, podcast, token string, take bool) (reconciliationPreview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(time.Now())
	p, ok := s.entries[token]
	if !ok || session == "" || p.session != session || p.podcast != podcast {
		return reconciliationPreview{}, false
	}
	if take {
		delete(s.entries, token)
	}
	return p, true
}

type reconciliationView struct {
	CSRF, Slug, Token string
	Preview           reconciliationPreview
	Rows              []reconciliationRow
	Next, Previous    string
}

func (app *App) handleReconciliationPreview(w http.ResponseWriter, r *http.Request) {
	app.previewReconciliation(w, r, "")
}
func (app *App) previewReconciliation(w http.ResponseWriter, r *http.Request, locator string) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	expected, err := expectedSettings(r, id)
	if err != nil {
		app.managementRefusal(w, r, badRequestText, 400, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	if !app.reconciliations.busy.CompareAndSwap(false, true) {
		app.managementRefusal(w, r, "PodCairn is busy with another preview. Try again shortly.", 429, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	defer app.reconciliations.busy.Store(false)
	ctx, cancel := context.WithTimeout(r.Context(), reconciliationTimeout)
	defer cancel()
	c := app.Roots.catalogue
	var p feedControl
	err = c.read(ctx, func(q *sql.Conn) error { var e error; p, e = loadFeedControl(ctx, q, id); return e })
	if err != nil || p.source < 0 || p.generation < 0 || uint64(p.generation) != expected.Generation || uint64(p.source) != expected.Source || p.held != "" || p.filters.Retired {
		app.managementRefusal(w, r, "The podcast changed in the meantime, is unsubscribed or needs a look first. Reload the page.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	if locator == "" && field(r, "selection") == "suggested" {
		var hint relocationHint
		err = c.read(ctx, func(q *sql.Conn) error { var e error; hint, e = currentRelocationHint(ctx, q, id, p); return e })
		if err != nil || hint.target == "" || hint.target == p.locator {
			app.managementRefusal(w, r, "The new address in the feed changed in the meantime. Reload the page.", 409, "/podcasts/"+publicID(id)+"#settings")
			return
		}
		locator = hint.target
	}
	if locator == "" {
		locator = p.locator
	}
	rotating := locator != p.locator
	if rotating {
		existing, e := app.directoryDuplicate(ctx, locator)
		if e != nil || existing {
			app.managementRefusal(w, r, "You may already be subscribed to this feed, or PodCairn is busy. Look at your podcasts, then try again.", 409, "/podcasts/"+publicID(id)+"#settings")
			return
		}
	}
	// Fetch only in response to an explicit management action. No prospective
	// response is admitted as current authority during a preview.
	feed, effective, _, err := fetchCatalogueSnapshotForPodcast(ctx, c, id, podcastClient(ctx, c, app.Client, nil, id), locator, FeedValidators{})
	defer feed.releaseCapacity()
	if err != nil || feed == nil || ctx.Err() != nil {
		app.managementRefusal(w, r, "The new feed address could not be read.", 422, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	if err = prepareFeedIdentities(ctx, c, id, feed, false); err != nil {
		app.managementRefusal(w, r, "The feed describes its episodes in a way that fits more than one recording, so nothing can be compared.", 422, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	scope := feedScope{requested: locator, effective: effective, source: p.source, generation: p.generation}
	if rotating {
		scope.source++
		scope.generation++
	}
	preview := reconciliationPreview{session: csrfToken(r), podcast: id, locator: locator, effective: effective, scope: scope, Rotating: rotating}
	err = c.read(ctx, func(q *sql.Conn) error {
		current, e := loadFeedControl(ctx, q, id)
		if e != nil {
			return e
		}
		if current.source != p.source || current.generation != p.generation || current.locator != p.locator {
			return errStaleReconciliation
		}
		plan, hash, e := publisherReconciliationPlan(ctx, q, id, current, scope, feed)
		if e != nil {
			return e
		}
		preview.confirmation = reconciliationConfirmation{original: p.locator, source: p.source, generation: p.generation, snapshot: hash, proposal: reconciliationDigest(plan)}
		preview.Known, preview.Proposed, preview.Ambiguous, preview.New, preview.Bulk = plan.known, plan.proposed, plan.ambiguous, plan.newCount, plan.bulk
		var total int
		if e = q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=?`, id).Scan(&total); e != nil {
			return e
		}
		if e = q.QueryRowContext(ctx, `SELECT count(*) FROM publisher_deferrals WHERE podcast_id=?`, id).Scan(&preview.Deferred); e != nil {
			return e
		}
		preview.Absent = total - plan.claimed
		if rotating {
			var stored sql.NullString
			if e = q.QueryRowContext(ctx, `SELECT show_guid FROM podcasts WHERE podcast_id=?`, id).Scan(&stored); e != nil {
				return e
			}
			preview.ShowIdentity = compareShowIdentity(stored.String, feed.Channel.show.guid())
		}
		for _, key := range plan.order {
			v := plan.entries[key]
			row := reconciliationRow{ID: reconciliationEntryID(v), Position: v.observation.position + 1, Date: v.observation.ep.PubDate, Distinct: distinctEligible(v)}
			switch v.reason {
			case "candidate":
				row.LocalID = v.episode
				if v.evidence == "exact-locator" {
					row.Evidence = "Same audio address and matching details"
				} else {
					row.Evidence = "Matching details, as for the other episodes"
				}
			case "bulk-history":
				row.Evidence = "Left open earlier"
			default:
				row.Evidence = "More than one fits, or too few details"
			}
			preview.rows = append(preview.rows, row)
		}
		return nil
	})
	if err != nil {
		app.managementRefusal(w, r, "The podcast changed while the preview was made. Start it again.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	token, err := app.reconciliations.put(preview)
	if err != nil {
		app.managementRefusal(w, r, "Too many previews are open. Cancel one, or try again later.", 429, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	http.Redirect(w, r, "/podcasts/"+publicID(id)+"/reconciliation/"+token, http.StatusSeeOther)
}
func (app *App) handleReconciliationView(w http.ResponseWriter, r *http.Request) {
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	token := r.PathValue("preview")
	p, ok := app.reconciliations.get(csrfToken(r), id, token, false)
	if !ok {
		app.managementRefusal(w, r, "This preview has expired. Start it again.", 409, "/problems")
		return
	}
	page := 0
	query, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil || len(query) > 1 {
		app.managementRefusal(w, r, "This page of the preview doesn’t exist.", 400, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	if len(query) != 0 {
		values := query["page"]
		if len(values) != 1 {
			app.managementRefusal(w, r, "This page of the preview doesn’t exist.", 400, "/podcasts/"+publicID(id)+"#settings")
			return
		}
		page, e = strconv.Atoi(values[0])
		if e != nil || strconv.Itoa(page) != values[0] || page < 0 || page > max(0, (len(p.rows)-1)/reconciliationPageSize) {
			app.managementRefusal(w, r, "This page of the preview doesn’t exist.", 400, "/podcasts/"+publicID(id)+"#settings")
			return
		}
	}
	start := page * reconciliationPageSize
	end := min(start+reconciliationPageSize, len(p.rows))
	v := reconciliationView{CSRF: csrfToken(r), Slug: publicID(id), Token: token, Preview: p, Rows: p.rows[start:end]}
	if end < len(p.rows) {
		v.Next = strconv.Itoa(page + 1)
	}
	if page > 0 {
		v.Previous = strconv.Itoa(page - 1)
	}
	app.render(w, r, "reconciliation.html", v)
}
func (app *App) handleReconciliationConfirm(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	action := field(r, "action")
	if action != "cancel" && (field(r, "confirm") != "yes" || action != "apply" && action != "distinct" && action != "distinct-all") {
		app.managementRefusal(w, r, "Tick the confirmation, then try again.", 400, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	if !app.reconciliations.busy.CompareAndSwap(false, true) {
		app.managementRefusal(w, r, "PodCairn is busy with another comparison. Try again shortly.", 429, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	defer app.reconciliations.busy.Store(false)
	p, ok := app.reconciliations.get(csrfToken(r), id, r.PathValue("preview"), true)
	if !ok {
		app.managementRefusal(w, r, "This preview has expired. Start it again.", 409, "/problems")
		return
	}
	back := "/podcasts/" + publicID(id) + "#settings"
	if action == "cancel" {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	c := p.confirmation
	switch action {
	case "apply":
		c.mappings = true
	case "distinct-all":
		c.distinctAll = true
	case "distinct":
		selected := field(r, "entry")
		for _, row := range p.rows {
			if row.ID == selected && row.Distinct {
				c.distinct = map[string]bool{selected: true}
				break
			}
		}
		if len(c.distinct) == 0 {
			app.managementRefusal(w, r, "The selected episodes can’t be used. Start the preview again.", 400, "/podcasts/"+publicID(id)+"#settings")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), reconciliationTimeout)
	defer cancel()
	feed, effective, validators, e := fetchCatalogueSnapshotForPodcast(ctx, app.Roots.catalogue, id, podcastClient(ctx, app.Roots.catalogue, app.Client, nil, id), p.locator, FeedValidators{})
	defer feed.releaseCapacity()
	if e != nil || feed == nil || effective != p.effective || ctx.Err() != nil {
		app.managementRefusal(w, r, "The feed changed or can’t be read. Start the preview again.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	unlock, ok := claimPodcast(r.Context(), id)
	if !ok {
		app.managementRefusal(w, r, "The podcast is busy. Start the preview again shortly.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	defer unlock()
	p.scope.validators = validators
	if e = commitCatalogueFeedReconciled(ctx, app.Roots.catalogue, id, p.scope, feed, nil, &c); e != nil {
		app.managementRefusal(w, r, "The podcast or the feed changed in the meantime. Start the preview again.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// Release only still-current changed companion declarations; a new feed
// generation or source requires a fresh explicit action. Normal scheduler
// admission, checked transport and version qualification remain authoritative.
func releaseMigratedCompanions(ctx context.Context, c *catalogue, podcast string, generation, source uint64) (int64, error) {
	var count int64
	err := c.write(ctx, func(tx *sql.Tx) error {
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if p.held != "" || p.filters.Retired || uint64(p.source) != source || uint64(p.generation) != generation || !p.acceptedSource.Valid || p.acceptedSource.Int64 != p.source || !p.acceptedGeneration.Valid || p.acceptedGeneration.Int64 != p.generation {
			return errStaleReconciliation
		}
		res, e := tx.ExecContext(ctx, `UPDATE companion_declarations SET migration_deferred=0 WHERE podcast_id=? AND source_generation=? AND generation=? AND migration_deferred=1`, podcast, p.source, p.generation)
		if e != nil {
			return e
		}
		count, e = res.RowsAffected()
		return e
	})
	return count, err
}
func (app *App) handleReconciliationResources(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	expected, e := expectedSettings(r, id)
	if e != nil || field(r, "confirm") != "yes" {
		app.managementRefusal(w, r, "Tick the confirmation, then try again.", 400, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	unlock, ok := claimPodcast(r.Context(), id)
	if !ok {
		app.managementRefusal(w, r, "The podcast is busy. Try again shortly.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	defer unlock()
	if _, e = releaseMigratedCompanions(r.Context(), app.Roots.catalogue, id, expected.Generation, expected.Source); e != nil {
		app.managementRefusal(w, r, "The podcast changed in the meantime. Reload the page.", 409, "/podcasts/"+publicID(id)+"#settings")
		return
	}
	http.Redirect(w, r, "/podcasts/"+publicID(id)+"#settings", 303)
}
