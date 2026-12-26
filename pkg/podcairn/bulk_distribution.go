package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Bulk publishing and approval repeat the single-podcast steps, each in its
// own transaction. A selection is previewed and confirmed like every other
// bulk action. New secrets appear once, in the answer to the confirmation:
// they are never part of the remembered selection or its outcomes.
const (
	bulkPublish = "publish"
	bulkApprove = "approve"
)

type bulkCredential struct {
	Kind, Label, Login string
}

type bulkIssued struct {
	Title, FeedURL, User, Password, URL string
	podcast                             string
}

// bulkCredentialForm reads what the new credentials of a selection share.
func bulkCredentialForm(r *http.Request) (bulkCredential, bool) {
	v := bulkCredential{Kind: field(r, "credential_type"), Label: strings.TrimSpace(field(r, "client")), Login: strings.TrimSpace(field(r, "username"))}
	if v.Kind == rssURL {
		v.Login = ""
	}
	return v, (v.Kind == rssBasic || v.Kind == rssURL) && validClientLabel(v.Label) && (v.Login == "" || validRSSLogin(v.Login))
}

// bulkDistributionReason tells why one podcast cannot take part, or "".
func bulkDistributionReason(ctx context.Context, q catalogueQuery, id, action string) (string, error) {
	var global, open bool
	var grants, pending int
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_global),EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=?1 AND `+rssOpenScopeSQL+`),(SELECT count(*) FROM rss_grants WHERE podcast_id=?1),(SELECT count(*) FROM rss_grants WHERE podcast_id=?1 AND restore_pending=1)`, id).Scan(&global, &open, &grants, &pending); e != nil {
		return "", e
	}
	switch {
	case !open:
		return "Skipped: the podcast needs a look first", nil
	case action == bulkApprove && pending == 0:
		return "Skipped: no login waits for approval", nil
	case action == bulkPublish && !global:
		return "Skipped: private RSS is off; turn it on under Settings, Private RSS", nil
	case action == bulkPublish && grants >= 8:
		return "Skipped: already has eight logins", nil
	}
	return "", nil
}

// bulkUnchanged tells whether a subscription is still the one the operator
// saw in the preview. It runs in the transaction that applies the action.
func bulkUnchanged(ctx context.Context, tx *sql.Tx, t bulkTarget) error {
	var same bool
	e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=? AND generation=? AND source_generation=?)`, t.ID, t.Generation, t.Source).Scan(&same)
	if e == nil && !same {
		e = errStaleSettings
	}
	return e
}

func (app *App) bulkPublish(ctx context.Context, t bulkTarget, want bulkCredential) (bulkIssued, string) {
	id := t.ID
	var issued rssIssued
	e := app.Roots.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := bulkUnchanged(ctx, tx, t); e != nil {
			return e
		}
		if reason, e := bulkDistributionReason(ctx, tx, id, bulkPublish); e != nil || reason != "" {
			return errors.Join(e, errAcquisitionHeld)
		}
		nonce, e := randomName("")
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO rss_podcasts(podcast_id,activation_id) VALUES(?,?)`, id, nonce); e != nil {
			return e
		}
		issued, e = issueRSSGrant(ctx, tx, app.rss.origin, id, want.Label, want.Kind, want.Login)
		return e
	})
	if errors.Is(e, errRSSLoginTaken) {
		return bulkIssued{}, "Not published: this username is already used for this podcast"
	}
	if e != nil {
		return bulkIssued{}, "Not saved: the podcast is busy or changed in the meantime"
	}
	app.rss.prepare(id)
	return bulkIssued{podcast: id, FeedURL: app.rss.origin + "/archive/" + id + "/feed.xml", User: issued.user, Password: issued.password, URL: issued.url}, "Published"
}

// bulkApprove approves the credentials that waited in the preview. Only an
// offline restore makes credentials wait, so none can join them meanwhile.
func (app *App) bulkApprove(ctx context.Context, t bulkTarget) string {
	id := t.ID
	var approved int64
	e := app.Roots.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := bulkUnchanged(ctx, tx, t); e != nil {
			return e
		}
		if reason, e := bulkDistributionReason(ctx, tx, id, bulkApprove); e != nil || reason != "" {
			return errors.Join(e, errAcquisitionHeld)
		}
		result, e := tx.ExecContext(ctx, `UPDATE rss_grants SET restore_pending=0 WHERE podcast_id=? AND restore_pending=1`, id)
		if e != nil {
			return e
		}
		approved, e = result.RowsAffected()
		return e
	})
	switch {
	case e != nil:
		return "Not saved: the podcast is busy or changed in the meantime"
	case approved == 1:
		return "1 login approved"
	}
	return fmt.Sprintf("%d logins approved", approved)
}

// addMatchingTargets selects every subscription the current filter shows, up
// to the batch limit, so that a large archive needs no page-by-page ticking.
func addMatchingTargets(ctx context.Context, c *catalogue, state *bulkState, label string) error {
	chosen := map[string]bool{}
	for _, t := range state.Targets {
		chosen[t.ID] = true
	}
	return c.read(ctx, func(q *sql.Conn) error {
		after := ""
		for {
			ids, e := labelIDPage(ctx, q, after, label, subscriptionPageSize)
			if e != nil {
				return e
			}
			for _, id := range ids {
				after = id
				if chosen[id] {
					continue
				}
				if len(state.Targets) == bulkTargetLimit {
					return errBudget
				}
				t := bulkTarget{ID: id}
				if e = q.QueryRowContext(ctx, `SELECT generation,source_generation FROM podcasts WHERE podcast_id=?`, id).Scan(&t.Generation, &t.Source); e != nil {
					return e
				}
				state.Targets = append(state.Targets, t)
			}
			if len(ids) < subscriptionPageSize {
				return nil
			}
		}
	})
}

// showIssued answers a bulk publication with its new credentials. They exist
// only in this response; a reload shows the outcomes without them.
func (app *App) showIssued(w http.ResponseWriter, r *http.Request, session, label, after string, issued []bulkIssued) {
	var v bulkView
	state, e := app.bulk.read(session)
	if e == nil {
		v, e = readBulkPage(r.Context(), app.Roots.catalogue, state, label, after)
	}
	titles := map[string]string{}
	if e != nil {
		// Never lose the secrets because the rest of the page failed.
		v = bulkView{Action: bulkPublish, First: "/bulk", Limit: bulkTargetLimit}
	}
	for _, row := range v.Results {
		titles[row.ID] = row.Title
	}
	for i := range issued {
		if issued[i].Title = titles[issued[i].podcast]; issued[i].Title == "" {
			issued[i].Title = publicID(issued[i].podcast)
		}
	}
	v.CSRF, v.Issued, v.Distribution = session, issued, true
	w.Header().Set("Cache-Control", "no-store")
	app.render(w, r, "bulk.html", v)
}
