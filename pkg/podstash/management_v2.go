package podstash

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"
)

type catalogueSummary struct {
	meta                                    PodcastMeta
	total, archived, skipped, pending, held int
	rows                                    []EpisodeView
}

func summarizeCatalogue(ctx context.Context, c *catalogue, id string, detail bool) (catalogueSummary, error) {
	var s catalogueSummary
	e := c.read(ctx, func(conn *sql.Conn) error {
		var e error
		s.meta, e = catalogueMeta(ctx, conn, id)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, conn, id, &s.meta); e != nil {
			return e
		}
		if e = conn.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(phase='archived'),0),coalesce(sum(phase='skipped'),0),coalesce(sum(phase='pending'),0),coalesce(sum(phase='held' OR error_code IS NOT NULL),0) FROM episodes WHERE podcast_id=?`, id).Scan(&s.total, &s.archived, &s.skipped, &s.pending, &s.held); e != nil {
			return e
		}
		var observations int
		if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE podcast_id=? AND kind IN ('conflict','unresolved','legacy_claim')`, id).Scan(&observations); e != nil {
			return e
		}
		s.held += observations
		if !detail {
			return nil
		}
		rows, e := conn.QueryContext(ctx, `SELECT title,coalesce(published,''),phase,verification_status,coalesce(final_size,0),coalesce(error_code,''),locator_source_generation FROM episodes WHERE podcast_id=? ORDER BY published DESC,episode_id LIMIT 500`, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var title, date, phase, verified, reason string
			var size int64
			var gen sql.NullInt64
			if e = rows.Scan(&title, &date, &phase, &verified, &size, &reason, &gen); e != nil {
				return e
			}
			t, _ := time.Parse(time.RFC3339Nano, date)
			state := "Held"
			switch phase {
			case "archived":
				state = "Recorded (" + verified + ")"
			case "pending":
				if reason == "" && gen.Valid && uint64(gen.Int64) == s.meta.SourceGeneration && !s.meta.MetadataHistoryUnknown {
					state = "Pending"
				}
			case "skipped":
				state = "Skipped"
			case "acquiring", "prepared":
				state = "Acquisition incomplete"
			}
			s.rows = append(s.rows, EpisodeView{Title: episodeLabel(&s.meta, &EpisodeEntry{Title: title}), State: state, PubDate: t, FileSize: size})
		}
		return rows.Err()
	})
	return s, e
}
func (app *App) catalogueHome(w http.ResponseWriter, r *http.Request) {
	ids, e := catalogueIDs(r.Context(), app.Roots.catalogue)
	if e != nil {
		http.Error(w, "archive unavailable", 503)
		return
	}
	var views []PodcastView
	for _, id := range ids {
		s, e := summarizeCatalogue(r.Context(), app.Roots.catalogue, id, false)
		if e != nil {
			http.Error(w, "archive view incomplete", 503)
			return
		}
		v := PodcastView{Meta: publicMeta(s.meta), TotalEpisodes: s.total, DownloadedEpisodes: s.archived, Held: s.meta.Invalid || s.meta.MetadataHistoryUnknown || s.held > 0, Failed: app.Heartbeat.Failed(id)}
		v.LastActivity, v.Polled = app.Heartbeat.LastPolled(id)
		if !v.Polled {
			v.LastActivity = s.meta.LastChangedAt
		}
		views = append(views, v)
	}
	app.render(w, "home.html", HomeData{CSRF: csrfToken(r), Podcasts: views})
}
func (app *App) catalogueDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	s, e := summarizeCatalogue(r.Context(), app.Roots.catalogue, id, true)
	if e != nil {
		http.Error(w, "archive unavailable", 503)
		return
	}
	app.render(w, "podcast.html", PodcastDetailView{CSRF: csrfToken(r), Meta: publicMeta(s.meta), TotalEpisodes: s.total, DownloadedEpisodes: s.archived, SkippedEpisodes: s.skipped, Episodes: s.rows})
}
func buildCatalogueOPML(ctx context.Context, c *catalogue) ([]byte, error) {
	ids, e := catalogueIDs(ctx, c)
	if e != nil {
		return nil, e
	}
	list := make([]PodcastMeta, 0, len(ids))
	for _, id := range ids {
		m, e := loadCatalogueMeta(ctx, c, id)
		if e != nil || m.Invalid {
			return nil, errCatalogue
		}
		e = c.read(ctx, func(conn *sql.Conn) error { return classifyCatalogue(ctx, conn, id, &m) })
		if e != nil {
			return nil, e
		}
		m.Title = podcastLabel(&m)
		m.Description = ""
		m.privateMetadata = nil
		list = append(list, m)
	}
	return ExportOPML(list)
}

func runCatalogueLocal(ctx context.Context, r *archiveRoots, client HTTPClient, req localRequest, locators []string, out io.Writer) error {
	encode := func(v any) error { return json.NewEncoder(out).Encode(v) }
	budget := newPassBudget(anchorDir(r.media))
	add := func(locator string) error {
		if !budget.attempt() {
			return errBudget
		}
		_, e := createCatalogueSubscription(ctx, r, scopedClient(ctx, client, budget), locator)
		return e
	}
	if len(locators) > 0 {
		for i, v := range locators {
			if e := add(v); e != nil {
				_ = encode(map[string]any{"completed": i, "requested": len(locators), "status": "partial"})
				return e
			}
		}
		return encode(map[string]any{"completed": len(locators), "status": "complete"})
	}
	summary := func(id string, detail bool) (localSummary, error) {
		s, e := summarizeCatalogue(ctx, r.catalogue, id, detail)
		return localSummary{ID: publicID(id), Title: podcastLabel(&s.meta), Paused: s.meta.Paused, Held: s.meta.Invalid || s.meta.MetadataHistoryUnknown || s.held > 0, Recorded: s.archived, Pending: s.pending, Skipped: s.skipped, HeldRows: s.held, FilterCount: len(s.meta.SkipPatterns), DownloadAfter: s.meta.DownloadAfter, Episodes: s.rows}, e
	}
	switch req.Action {
	case "list":
		ids, e := catalogueIDs(ctx, r.catalogue)
		if e != nil {
			return e
		}
		list := make([]localSummary, 0, len(ids))
		for _, id := range ids {
			v, e := summary(id, false)
			if e != nil {
				return e
			}
			list = append(list, v)
		}
		return encode(list)
	case "export":
		if !req.Confirm {
			return errSettings
		}
		data, e := buildCatalogueOPML(ctx, r.catalogue)
		if e != nil {
			return e
		}
		n, e := out.Write(data)
		if e != nil || n != len(data) {
			return io.ErrShortWrite
		}
		return nil
	case "add":
		if e := add(req.Locator); e != nil {
			return e
		}
		return encode(map[string]string{"status": "complete"})
	}
	id, e := resolveCatalogue(ctx, r.catalogue, req.Archive)
	if e != nil {
		return e
	}
	switch req.Action {
	case "show":
		v, e := summary(id, true)
		if e != nil {
			return e
		}
		return encode(v)
	case "refresh":
		if e = refreshCatalogue(ctx, r, scopedClient(ctx, client, budget), id, nil); e != nil {
			return e
		}
	case "pause", "resume", "date", "filter-add", "filter-remove", "rotate", "new":
		e = editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool {
			switch req.Action {
			case "pause", "resume":
				m.Paused = req.Action == "pause"
				return true
			case "date":
				if req.Date == "" {
					m.DownloadAfter = nil
					return true
				}
				date, e := time.Parse("2006-01-02", req.Date)
				if e != nil {
					return false
				}
				m.DownloadAfter = &date
				return true
			case "filter-add":
				if req.Pattern == "" {
					return false
				}
				m.SkipPatterns = append(m.SkipPatterns, req.Pattern)
				return validFilters(m.SkipPatterns)
			case "filter-remove":
				if req.Index == nil || *req.Index < 0 || *req.Index >= len(m.SkipPatterns) {
					return false
				}
				m.SkipPatterns = slices.Delete(m.SkipPatterns, *req.Index, *req.Index+1)
				return true
			case "rotate":
				return req.Confirm && rotateSource(m, req.Locator)
			case "new":
				if !req.Confirm || !validNewLocator(req.Locator) || req.Locator == m.FeedURL {
					return false
				}
				m.Paused = true
				return true
			}
			return false
		})
		if e != nil {
			return e
		}
		if req.Action == "new" {
			if e = add(req.Locator); e != nil {
				return e
			}
		}
	default:
		return errSettings
	}
	return encode(map[string]string{"status": "complete"})
}
