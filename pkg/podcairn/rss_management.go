package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"time"
)

type rssManagementView struct {
	CSRF, Action, FeedURL, Title                   string
	Global, Enabled, PerPodcast, ContextRestricted bool
	Grants                                         []string
	CreatedUser, CreatedPassword                   string
}

func (app *App) rssManagement(w http.ResponseWriter, r *http.Request) {
	if app.rss == nil {
		http.NotFound(w, r)
		return
	}
	c := app.Roots.catalogue
	v := rssManagementView{CSRF: csrfToken(r), Action: "/distribution", Title: "Private archive RSS"}
	var id string
	if r.PathValue("slug") != "" {
		var ok bool
		id, ok = app.resolve(w, r)
		if !ok {
			return
		}
		v.PerPodcast = true
		v.Action = "/podcasts/" + publicID(id) + "/distribution"
		v.FeedURL = app.rss.origin + "/archive/" + id + "/feed.xml"
	}
	if r.Method == http.MethodPost {
		action := r.PostForm.Get("action")
		if len(r.PostForm["action"]) != 1 {
			http.Error(w, "invalid action", 400)
			return
		}
		// Control changes and admission share the podcast lock. Global disable
		// is a single durable transaction; already admitted reads may finish.
		if id != "" {
			unlock, ok := tryLockPodcast(id)
			if !ok {
				http.Error(w, "archive busy", 503)
				return
			}
			defer unlock()
		}
		if action == "create" || action == "rotate" {
			var e error
			v.CreatedUser, e = randomName("")
			if e == nil {
				v.CreatedPassword, e = rssGrantSecret()
			}
			if e != nil {
				http.Error(w, "credential creation unavailable", 503)
				return
			}
		}
		e := c.write(r.Context(), func(tx *sql.Tx) error {
			ctx := r.Context()
			if id == "" {
				switch action {
				case "enable":
					_, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rss_global(singleton) VALUES(1)`)
					return e
				case "disable":
					_, e := tx.ExecContext(ctx, `DELETE FROM rss_global`)
					return e
				default:
					return errAcquisitionHeld
				}
			}
			// Revocation/disable is always available, including held podcasts.
			switch action {
			case "disable":
				_, e := tx.ExecContext(ctx, `DELETE FROM rss_podcasts WHERE podcast_id=?`, id)
				return e
			case "revoke":
				if !rssID(r.PostForm.Get("grant")) {
					return errAcquisitionHeld
				}
				return exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, r.PostForm.Get("grant")))
			}
			var eligible bool
			if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE podcast_id=? AND held_reason IS NULL AND metadata_history_unknown=0 AND index_history_unknown=0 AND NOT `+mediaProtectionIncompleteSQL+`)`, id).Scan(&eligible); e != nil {
				return e
			}
			if !eligible {
				return errAcquisitionHeld
			}
			switch action {
			case "enable":
				_, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rss_podcasts(podcast_id) VALUES(?)`, id)
				return e
			case "create", "rotate":
				if action == "rotate" {
					if !rssID(r.PostForm.Get("grant")) {
						return errAcquisitionHeld
					}
					if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, r.PostForm.Get("grant"))); e != nil {
						return e
					}
				}
				var all, per int
				if e := tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN podcast_id=? THEN 1 END) FROM rss_grants`, id).Scan(&all, &per); e != nil {
					return e
				}
				if all >= 128 || per >= 8 {
					return errBudget
				}
				salt, e := rssRandom(32)
				if e != nil {
					return e
				}
				_, e = tx.ExecContext(ctx, `INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at) VALUES(?,?,?,?,?)`, v.CreatedUser, id, salt, rssVerifier(salt, v.CreatedPassword), time.Now().UTC().Format(time.RFC3339Nano))
				return e
			default:
				return errAcquisitionHeld
			}
		})
		if e != nil {
			http.Error(w, "distribution change unavailable", 409)
			return
		}
		if v.CreatedPassword == "" {
			http.Redirect(w, r, v.Action, http.StatusSeeOther)
			return
		}
	}
	e := c.read(r.Context(), func(conn *sql.Conn) error {
		ctx := r.Context()
		if e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_global)`).Scan(&v.Global); e != nil {
			return e
		}
		if id == "" {
			return nil
		}
		if e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_podcasts WHERE podcast_id=?)`, id).Scan(&v.Enabled); e != nil {
			return e
		}
		m, e := catalogueMeta(ctx, conn, id)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, conn, id, &m); e != nil {
			return e
		}
		v.Title = podcastLabel(&m)
		v.ContextRestricted = m.MetadataContextRestricted
		rows, e := conn.QueryContext(ctx, `SELECT grant_id FROM rss_grants WHERE podcast_id=? ORDER BY created_at,grant_id LIMIT 9`, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var grant string
			if e = rows.Scan(&grant); e != nil {
				return e
			}
			v.Grants = append(v.Grants, grant)
		}
		return rows.Err()
	})
	if e != nil || len(v.Grants) > 8 {
		http.Error(w, "distribution unavailable", 503)
		return
	}
	app.render(w, r, "distribution.html", v)
}
func (app *App) archiveOPML(w http.ResponseWriter, r *http.Request) {
	if app.rss == nil {
		http.NotFound(w, r)
		return
	}
	var feeds []PodcastMeta
	e := app.Roots.catalogue.read(r.Context(), func(conn *sql.Conn) error {
		ctx := r.Context()
		rows, e := conn.QueryContext(ctx, `SELECT p.podcast_id FROM podcasts p WHERE `+rssScopeSQL+` ORDER BY p.podcast_id LIMIT ?`, maxSubscriptions+1)
		if e != nil {
			return e
		}
		var ids []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			ids = append(ids, id)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if len(ids) > maxSubscriptions {
			return errBudget
		}
		for _, id := range ids {
			m, e := catalogueMeta(ctx, conn, id)
			if e != nil {
				return e
			}
			if e = classifyCatalogue(ctx, conn, id, &m); e != nil {
				return e
			}
			feeds = append(feeds, PodcastMeta{Title: podcastLabel(&m), FeedURL: app.rss.origin + "/archive/" + id + "/feed.xml"})
		}
		return nil
	})
	if e != nil {
		http.Error(w, "archive list unavailable", 503)
		return
	}
	out, e := ExportOPML(feeds)
	if e != nil {
		http.Error(w, "archive list exceeds limit", 503)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="podcairn-private-archives.opml"`)
	_, _ = w.Write(out)
}
func deleteRSSScope(ctx context.Context, tx *sql.Tx, id string) error {
	for _, q := range []string{`DELETE FROM rss_grants WHERE podcast_id=?`, `DELETE FROM rss_podcasts WHERE podcast_id=?`} {
		if _, e := tx.ExecContext(ctx, q, id); e != nil {
			return e
		}
	}
	return nil
}
