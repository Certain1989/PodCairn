package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type rssGrantView struct {
	ID, Label, Login, Created, Kind string
	RestorePending                  bool
}
type rssManagementView struct {
	liveView
	CSRF, Action, FeedURL, Title, PodcastPath, ArchiveID                  string
	Global, Enabled, PerPodcast, ContextRestricted, Restricted            bool
	Grants                                                                []rssGrantView
	CreatedID, CreatedUser, CreatedPassword, CreatedLabel, CreatedURL     string
	ConfirmAction, ConfirmGrant, ConfirmLabel, ConfirmEpoch, Confirmation string
	ConfirmKind, ConfirmLogin, SuggestedLogin                             string
	Feed                                                                  *feedReadiness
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
	v := rssManagementView{liveView: newLiveView(false), CSRF: csrfToken(r), Action: "/settings/distribution", Title: "Private RSS settings"}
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
		if len(r.PostForm["action"]) != 1 || len(r.PostForm["grant"]) > 1 || len(r.PostForm["confirmation"]) > 1 || len(r.PostForm["label"]) > 1 || len(r.PostForm["activation"]) > 1 || len(r.PostForm["credential_type"]) > 1 || len(r.PostForm["username"]) > 1 {
			http.Error(w, badRequestText, 400)
			return
		}
		// From here on the action is one of a fixed list and may be logged.
		switch strings.TrimPrefix(action, "prepare-") {
		case "enable", "disable", "create", "rotate", "revoke", "reactivate":
		default:
			http.Error(w, badRequestText, 400)
			return
		}
		grant := r.PostForm.Get("grant")
		epoch := r.PostForm.Get("activation")
		kind := r.PostForm.Get("credential_type")
		if (action != "create" && kind != "") || (kind != "" && kind != rssBasic && kind != rssURL) {
			http.Error(w, badRequestText, 400)
			return
		}
		if kind == "" {
			kind = rssBasic
		}
		if strings.HasPrefix(action, "prepare-") {
			action = strings.TrimPrefix(action, "prepare-")
			if (action != "rotate" && action != "revoke" && action != "reactivate" && action != "disable") || (action == "disable" && grant != "") || (action != "disable" && (id == "" || !rssID(grant))) {
				http.Error(w, badRequestText, 400)
				return
			}
			v.ConfirmAction, v.ConfirmGrant = action, grant
		} else {
			if (action == "rotate" || action == "revoke" || action == "reactivate" || action == "disable") && !validConfirmation(r, r.PostForm.Get("confirmation"), "rss", id, action, grant, epoch) {
				http.Error(w, "The confirmation is missing or too old. Go back to the settings and start again.", 409)
				return
			}
			if (action == "rotate" || action == "revoke" || action == "reactivate") && (id == "" || !rssID(grant)) || (action != "rotate" && action != "revoke" && action != "reactivate" && grant != "") {
				http.Error(w, badRequestText, 400)
				return
			}
			label := strings.TrimSpace(r.PostForm.Get("label"))
			if action == "create" && !validClientLabel(label) || action != "create" && label != "" {
				http.Error(w, "Use a name of up to 40 characters that contains no password or address.", 400)
				return
			}
			login := strings.TrimSpace(r.PostForm.Get("username"))
			if login != "" && (action != "create" || kind == rssBasic && !validRSSLogin(login)) {
				app.managementRefusal(w, r, "Use a username of 1 to 32 letters, digits, dots, hyphens or underscores.", http.StatusBadRequest, v.Action)
				return
			}
			if kind == rssURL {
				login = ""
			}
			// These are single catalogue transactions about credentials, not
			// files, so they need no podcast lock: a leaked credential can be
			// revoked while downloads run. Requests check the grant again right
			// before their first byte; already admitted reads may finish.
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
						return errors.Join(deleteDeliveryChecks(ctx, tx), exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_global WHERE activation_id=?`, epoch)))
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
				if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE podcast_id=? AND `+rssOpenScopeSQL+`)`, id).Scan(&eligible); e != nil {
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
						if e := tx.QueryRowContext(ctx, `SELECT client_label,credential_type,coalesce(login_name,'') FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, grant).Scan(&label, &kind, &login); e != nil {
							return e
						}
						if !validClientLabel(label) {
							label = ""
						}
						if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM rss_grants WHERE podcast_id=? AND grant_id=?`, id, grant)); e != nil {
							return e
						}
					}
					issued, e := issueRSSGrant(ctx, tx, app.rss.origin, id, label, kind, login)
					if e != nil {
						return e
					}
					v.CreatedID, v.CreatedLabel, v.CreatedUser, v.CreatedPassword, v.CreatedURL = issued.id, label, issued.user, issued.password, issued.url
					// Construct the one-time result before commit. A failed view
					// read must not leave a credential the operator never saw.
					return loadRSSManagementView(ctx, tx, id, &v)
				default:
					return errAcquisitionHeld
				}
			})
			if e != nil {
				v.CreatedPassword = ""
				reason, status := rssChangeRefusal(e)
				slog.Warn("private RSS change refused", "action", action, "podcast", publicID(id), "reason", failureReason(e))
				app.managementRefusal(w, r, reason, status, v.Action)
				return
			}
			if action == "enable" && id != "" {
				app.rss.prepare(id)
			} else if action == "enable" {
				app.rss.prepareAll()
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
			if errors.Is(e, sql.ErrNoRows) || errors.Is(e, errAcquisitionHeld) {
				app.managementRefusal(w, r, "The setting or login changed in the meantime. Go back to the settings and choose it again.", http.StatusConflict, v.Action)
			} else {
				app.unavailablePage(w, r, "The Private RSS settings could not be read.")
			}
			return
		}
	}
	if v.ConfirmAction != "" {
		v.Confirmation = issueConfirmation(r, "rss", id, v.ConfirmAction, v.ConfirmGrant, v.ConfirmEpoch)
		if v.Confirmation == "" {
			http.Error(w, "PodCairn could not prepare the confirmation. Try again shortly.", 503)
			return
		}
	}
	page := "distribution.html"
	if id != "" {
		if v.Enabled && v.Global && !v.Restricted {
			if feed, e := app.rss.feedReadiness(r.Context(), id); e == nil && feed.Episodes > 0 {
				v.Feed, v.liveView = &feed, newLiveView(!feed.Ready() || feed.Rechecking())
			}
		}
		page = "podcast_distribution.html"
	}
	app.render(w, r, page, v)
}

type rssIssued struct{ id, user, password, url string }

// issueRSSGrant creates one credential. The caller shows the secret exactly
// once; only its salted verifier is stored.
func issueRSSGrant(ctx context.Context, tx *sql.Tx, origin, podcast, label, kind, login string) (v rssIssued, e error) {
	if v.id, e = randomName(""); e != nil {
		return v, e
	}
	if v.password, e = rssGrantSecret(); e != nil {
		return v, e
	}
	var per int
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM rss_grants WHERE podcast_id=?`, podcast).Scan(&per); e != nil {
		return v, e
	}
	if per >= 8 {
		return v, errBudget
	}
	salt, e := rssRandom(32)
	if e != nil {
		return v, e
	}
	if kind == rssBasic {
		if login == "" {
			if login, e = freeRSSLogin(ctx, tx, podcast); e != nil {
				return v, e
			}
		}
		var taken bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_grants WHERE podcast_id=? AND login_name=?)`, podcast, login).Scan(&taken); e != nil {
			return v, e
		}
		if taken {
			return v, errRSSLoginTaken
		}
		v.user = login
	}
	cred := rssCredential{kind, v.id, v.password}
	if kind == rssURL {
		v.url = cred.base(origin, podcast) + "/feed.xml"
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at,client_label,credential_type,login_name) VALUES(?,?,?,?,?,?,?,nullif(?,''))`, v.id, podcast, salt, cred.verifier(salt), time.Now().UnixMilli(), label, kind, login)
	return v, e
}

var errRSSLoginTaken = errors.New("user name already used for this podcast")

// freeRSSLogin proposes the shortest unused name; at most eight grants exist.
func freeRSSLogin(ctx context.Context, q catalogueQuery, podcast string) (string, error) {
	for i := 1; i <= 9; i++ {
		name := "listener"
		if i > 1 {
			name += strconv.Itoa(i)
		}
		var taken bool
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_grants WHERE podcast_id=? AND login_name=?)`, podcast, name).Scan(&taken); e != nil || !taken {
			return name, e
		}
	}
	return "", errBudget
}

func rssChangeRefusal(e error) (string, int) {
	switch {
	case errors.Is(e, errRSSLoginTaken):
		return "Another login of this podcast already uses this username. Choose a different one.", http.StatusConflict
	case errors.Is(e, errBudget):
		return "This podcast already has eight logins. Revoke one you no longer need first.", http.StatusConflict
	case errors.Is(e, errWriterBusy):
		return "PodCairn was busy saving other work, so nothing was changed. Try again in a moment.", http.StatusServiceUnavailable
	case errors.Is(e, sql.ErrNoRows):
		return "The login or setting changed in the meantime. Go back to the settings and choose it again.", http.StatusConflict
	}
	return "This podcast needs a look first, or the login changed in the meantime, so nothing was changed. You can still revoke existing logins.", http.StatusConflict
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
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE podcast_id=? AND `+rssOpenScopeSQL+`)`, id).Scan(&available); e != nil {
		return e
	}
	v.Restricted = !available
	rows, e := q.QueryContext(ctx, `SELECT grant_id,client_label,coalesce(login_name,''),created_at,credential_type,restore_pending FROM rss_grants WHERE podcast_id=? ORDER BY created_at,grant_id LIMIT 9`, id)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var g rssGrantView
		var created int64
		if e = rows.Scan(&g.ID, &g.Label, &g.Login, &created, &g.Kind, &g.RestorePending); e != nil {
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
	if v.SuggestedLogin, e = freeRSSLogin(ctx, q, id); e != nil {
		return e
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
				v.ConfirmLabel, v.ConfirmKind, v.ConfirmLogin = g.Label, g.Kind, g.Login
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
		app.unavailablePage(w, r, "The list of podcasts could not be read.")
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
