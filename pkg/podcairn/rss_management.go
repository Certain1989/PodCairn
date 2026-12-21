package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type rssGrantView struct {
	ID, Label, Created, Kind string
	RestorePending           bool
}
type rssManagementView struct {
	CSRF, Action, FeedURL, Title, PodcastPath, ArchiveID                  string
	Global, Enabled, PerPodcast, ContextRestricted, Restricted            bool
	Grants                                                                []rssGrantView
	CreatedUser, CreatedPassword, CreatedLabel, CreatedURL                string
	ConfirmAction, ConfirmGrant, ConfirmLabel, ConfirmEpoch, Confirmation string
	ConfirmKind                                                           string
}

// Labels are optional nonsecret operator text, not an identity or authorization
// field. Keep them shorter than generated passwords and reject generated IDs,
// URLs, control/format characters and punctuation used by private locators.
func validClientLabel(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > 40 || len(s) > 160 || rssID(s) || strings.Contains(strings.ToLower(s), "www.") {
		return false
	}
	for _, ch := range s {
		if !unicode.IsLetter(ch) && !unicode.IsNumber(ch) && !unicode.IsMark(ch) && !strings.ContainsRune(" -_.()", ch) {
			return false
		}
	}
	return true
}

func (app *App) rssManagement(w http.ResponseWriter, r *http.Request) {
	if app.rss == nil {
		http.NotFound(w, r)
		return
	}
	c := app.Roots.catalogue
	v := rssManagementView{CSRF: csrfToken(r), Action: "/settings/distribution", Title: "Private RSS settings"}
	var id string
	if r.PathValue("slug") != "" {
		var ok bool
		id, ok = app.resolve(w, r)
		if !ok {
			return
		}
		v.PerPodcast = true
		v.ArchiveID = publicID(id)
		v.PodcastPath = "/podcasts/" + v.ArchiveID
		v.Action = v.PodcastPath + "/distribution"
		v.FeedURL = app.rss.origin + "/archive/" + id + "/feed.xml"
	}
	if r.Method == http.MethodPost {
		action := r.PostForm.Get("action")
		if len(r.PostForm["action"]) != 1 || len(r.PostForm["grant"]) > 1 || len(r.PostForm["confirmation"]) > 1 || len(r.PostForm["label"]) > 1 || len(r.PostForm["activation"]) > 1 || len(r.PostForm["credential_type"]) > 1 {
			http.Error(w, "invalid action", 400)
			return
		}
		grant := r.PostForm.Get("grant")
		epoch := r.PostForm.Get("activation")
		kind := r.PostForm.Get("credential_type")
		if (action != "create" && kind != "") || (kind != "" && kind != rssBasic && kind != rssURL) {
			http.Error(w, "invalid credential type", 400)
			return
		}
		if kind == "" {
			kind = rssBasic
		}
		if strings.HasPrefix(action, "prepare-") {
			action = strings.TrimPrefix(action, "prepare-")
			if (action != "rotate" && action != "revoke" && action != "reactivate" && action != "disable") || (action == "disable" && grant != "") || (action != "disable" && (id == "" || !rssID(grant))) {
				http.Error(w, "invalid confirmation target", 400)
				return
			}
			v.ConfirmAction, v.ConfirmGrant = action, grant
		} else {
			if (action == "rotate" || action == "revoke" || action == "reactivate" || action == "disable") && !validConfirmation(r, r.PostForm.Get("confirmation"), "rss", id, action, grant, epoch) {
				http.Error(w, "confirmation missing or expired; return to settings", 409)
				return
			}
			if (action == "rotate" || action == "revoke" || action == "reactivate") && (id == "" || !rssID(grant)) || (action != "rotate" && action != "revoke" && action != "reactivate" && grant != "") {
				http.Error(w, "invalid confirmation target", 400)
				return
			}
			label := strings.TrimSpace(r.PostForm.Get("label"))
			if action == "create" && !validClientLabel(label) || action != "create" && label != "" {
				http.Error(w, "use a nonsecret client name of at most 40 characters", 400)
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
						nonce, e := randomName("")
						if e != nil {
							return e
						}
						_, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO rss_global(singleton,activation_id) VALUES(1,?)`, nonce)
						return e
					case "disable":
						return exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_global WHERE activation_id=?`, epoch))
					default:
						return errAcquisitionHeld
					}
				}
				// Revocation and disable remain available even for a restricted archive.
				switch action {
				case "disable":
					return exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_podcasts WHERE podcast_id=? AND activation_id=?`, id, epoch))
				case "revoke":
					return exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, grant))
				}
				var eligible bool
				if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE podcast_id=? AND held_reason IS NULL AND NOT `+mediaProtectionIncompleteSQL+`)`, id).Scan(&eligible); e != nil {
					return e
				}
				if !eligible {
					return errAcquisitionHeld
				}
				switch action {
				case "enable":
					nonce, e := randomName("")
					if e != nil {
						return e
					}
					_, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO rss_podcasts(podcast_id,activation_id) VALUES(?,?)`, id, nonce)
					return e
				case "reactivate":
					return exactlyOne(tx.ExecContext(ctx, `UPDATE rss_grants SET restore_pending=0 WHERE podcast_id=? AND grant_id=? AND restore_pending=1`, id, grant))
				case "create", "rotate":
					if action == "rotate" {
						if e := tx.QueryRowContext(ctx, `SELECT client_label,credential_type FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, grant).Scan(&label, &kind); e != nil {
							return e
						}
						if !validClientLabel(label) {
							label = ""
						}
						if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, grant)); e != nil {
							return e
						}
					}
					var per int
					if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM rss_grants WHERE podcast_id=?`, id).Scan(&per); e != nil {
						return e
					}
					if per >= 8 {
						return errBudget
					}
					salt, e := rssRandom(32)
					if e != nil {
						return e
					}
					v.CreatedLabel = label
					cred := rssCredential{kind, v.CreatedUser, v.CreatedPassword}
					if kind == rssURL {
						v.CreatedURL = cred.base(app.rss.origin, id) + "/feed.xml"
					}
					_, e = tx.ExecContext(ctx, `INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at,client_label,credential_type) VALUES(?,?,?,?,?,?,?)`, v.CreatedUser, id, salt, cred.verifier(salt), time.Now().UnixMilli(), label, kind)
					if e != nil {
						return e
					}
					// Construct the one-time result before commit. A failed view
					// read must not leave a credential the operator never saw.
					return loadRSSManagementView(ctx, tx, id, &v)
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
	}
	if v.CreatedPassword == "" {
		e := c.read(r.Context(), func(conn *sql.Conn) error { return loadRSSManagementView(r.Context(), conn, id, &v) })
		if e != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(e, sql.ErrNoRows) || errors.Is(e, errAcquisitionHeld) {
				status = http.StatusConflict
			}
			http.Error(w, "distribution unavailable or selection changed", status)
			return
		}
	}
	if v.ConfirmAction != "" {
		v.Confirmation = issueConfirmation(r, "rss", id, v.ConfirmAction, v.ConfirmGrant, v.ConfirmEpoch)
		if v.Confirmation == "" {
			http.Error(w, "confirmation unavailable", 503)
			return
		}
	}
	page := "distribution.html"
	if id != "" {
		page = "podcast_distribution.html"
	}
	app.render(w, r, page, v)
}

// A consistent bounded view is read either in the grant-creation transaction
// or in a normal read transaction. No credential verifier enters the view.
func loadRSSManagementView(ctx context.Context, q catalogueQuery, id string, v *rssManagementView) error {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_global)`).Scan(&v.Global); e != nil {
		return e
	}
	if id == "" {
		if v.ConfirmAction != "" {
			return q.QueryRowContext(ctx, `SELECT activation_id FROM rss_global WHERE singleton=1`).Scan(&v.ConfirmEpoch)
		}
		return nil
	}
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_podcasts WHERE podcast_id=?)`, id).Scan(&v.Enabled); e != nil {
		return e
	}
	m, e := managementMeta(ctx, q, id)
	if e != nil {
		return e
	}
	if e = classifyCatalogue(ctx, q, id, &m); e != nil {
		return e
	}
	v.Title = podcastLabel(&m)
	if v.Title == "" {
		v.Title = "Podcast"
	}
	v.ContextRestricted = m.MetadataContextRestricted
	// Distinguish configuration from actual admission. No inference of health.
	var available bool
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE podcast_id=? AND `+rssArchiveScopeSQL+` AND NOT `+mediaProtectionIncompleteSQL+`)`, id).Scan(&available); e != nil {
		return e
	}
	v.Restricted = !available
	rows, e := q.QueryContext(ctx, `SELECT grant_id,client_label,created_at,credential_type,restore_pending FROM rss_grants WHERE podcast_id=? ORDER BY created_at,grant_id LIMIT 9`, id)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var g rssGrantView
		var created int64
		if e = rows.Scan(&g.ID, &g.Label, &created, &g.Kind, &g.RestorePending); e != nil {
			return e
		}
		g.Created = time.UnixMilli(created).UTC().Format("2006-01-02 15:04 UTC")
		if !validClientLabel(g.Label) {
			g.Label = ""
		}
		v.Grants = append(v.Grants, g)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if e = rows.Close(); e != nil {
		return e
	}
	if len(v.Grants) > 8 {
		return errCatalogue
	}
	if v.ConfirmAction == "disable" {
		return q.QueryRowContext(ctx, `SELECT activation_id FROM rss_podcasts WHERE podcast_id=?`, id).Scan(&v.ConfirmEpoch)
	}
	if v.ConfirmGrant != "" {
		for _, g := range v.Grants {
			if g.ID == v.ConfirmGrant {
				if v.ConfirmAction == "reactivate" && !g.RestorePending {
					return errAcquisitionHeld
				}
				v.ConfirmLabel, v.ConfirmKind = g.Label, g.Kind
				return nil
			}
		}
		return errAcquisitionHeld
	}
	return nil
}

func (app *App) archiveOPML(w http.ResponseWriter, r *http.Request) {
	if app.rss == nil {
		http.NotFound(w, r)
		return
	}
	spool, e := stageCatalogueOPML(r.Context(), app.Roots.catalogue, app.rss.origin)
	if e != nil {
		app.unavailablePage(w, r, "archive list unavailable")
		return
	}
	defer spool.close()
	serveOPML(w, spool, "podcairn-private-archives.opml")
}

func deleteRSSScope(ctx context.Context, tx *sql.Tx, id string) error {
	for _, q := range []string{`DELETE FROM rss_grants WHERE podcast_id=?`, `DELETE FROM rss_podcasts WHERE podcast_id=?`} {
		if _, e := tx.ExecContext(ctx, q, id); e != nil {
			return e
		}
	}
	return nil
}
