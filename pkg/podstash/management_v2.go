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
	integrity                               archiveStatus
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
		now := time.Now().UTC()
		s.integrity, e = readArchiveStatus(ctx, conn, id, now, s.meta.Invalid || s.meta.MetadataHistoryUnknown)
		if e != nil {
			return e
		}
		a := s.integrity
		s.total = a.Eligible + a.Skipped
		s.archived = a.Owned
		s.skipped = a.Skipped
		s.pending = a.Pending
		s.held = a.Held + a.Ambiguous + a.Unreadable
		if !detail {
			return nil
		}
		rows, e := conn.QueryContext(ctx, `SELECT e.episode_id,e.title,coalesce(e.published,''),e.phase,coalesce(e.final_size,0),coalesce(e.checked_at,''),coalesce(i.phase,''),coalesce(i.held_reason,''),`+integrityBucket+integrityFrom+` ORDER BY e.published DESC,e.episode_id LIMIT 500`, now.Add(-verificationFreshness).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var episode, title, date, phase, checked, intent, hold, bucket string
			var size int64
			if e = rows.Scan(&episode, &title, &date, &phase, &size, &checked, &intent, &hold, &bucket); e != nil {
				return e
			}
			t, _ := time.Parse(time.RFC3339Nano, date)
			c, _ := time.Parse(time.RFC3339Nano, checked)
			v := EpisodeView{Title: episodeLabel(&s.meta, &EpisodeEntry{Title: title}), State: bucket, PubDate: t, FileSize: size, CheckedAt: c}
			if phase == "archived" {
				v.ID = episode
			}
			switch intent {
			case "repair_preview":
				v.RepairState = "Repair preview"
			case "repair_approved", "repair_exchanged":
				v.RepairState = "Repair pending"
			case "published_cleanup":
				v.RepairState = "Cleanup pending"
			case "acquiring", "prepared":
				v.RepairState = "Acquisition incomplete"
			}
			if hold != "" {
				v.RepairState += " (held)"
			}
			s.rows = append(s.rows, v)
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
		v := PodcastView{Meta: publicMeta(s.meta), TotalEpisodes: s.total, DownloadedEpisodes: s.archived, Held: s.integrity.Health == "Degraded", Failed: app.Heartbeat.Failed(id), Integrity: &s.integrity}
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
	app.render(w, "podcast.html", PodcastDetailView{CSRF: csrfToken(r), Meta: publicMeta(s.meta), TotalEpisodes: s.total, DownloadedEpisodes: s.archived, SkippedEpisodes: s.skipped, Episodes: s.rows, Integrity: &s.integrity})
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
		return localSummary{ID: publicID(id), Title: podcastLabel(&s.meta), Paused: s.meta.Paused, Held: s.integrity.Health == "Degraded", Recorded: s.archived, Pending: s.pending, Skipped: s.skipped, HeldRows: s.held, FilterCount: len(s.meta.SkipPatterns), DownloadAfter: s.meta.DownloadAfter, Episodes: s.rows, Integrity: &s.integrity}, e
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
	case "repair-plan", "repair-preview", "repair-confirm", "repair-cancel":
		report, e := runLocalRepair(ctx, r, client, id, req)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "verify":
		report, e := verifyPodcast(ctx, r, id, req.Episode)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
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
