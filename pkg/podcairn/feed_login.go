package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// feedLogin is the operator's user name and password for one subscription's
// server. It is sent only over HTTPS and only to the origin of the feed's own
// address, which also covers media on the same server. It is stored like a
// secret feed address and never shown again.
type feedLogin struct{ username, password string }

const maxFeedUsername, maxFeedPassword = 255, 1024

func (l *feedLogin) valid() bool {
	control := func(r rune) bool { return r < 0x20 || r == 0x7f }
	return l != nil && l.username+l.password != "" && len(l.username) <= maxFeedUsername && len(l.password) <= maxFeedPassword &&
		!strings.Contains(l.username, ":") && !strings.ContainsFunc(l.username, control) && !strings.ContainsFunc(l.password, control)
}

// evidence is the retained private form of a login. The ordinary recognition
// of private values then keeps it out of RSS, labels and file names. An e-mail
// address identifies the subscriber; another short user name is often an
// ordinary word, which cannot be recognised without hiding unrelated text.
func (l *feedLogin) evidence() string {
	v := url.Values{"password": {l.password}}
	if strings.Contains(l.username, "@") {
		v.Set("token", l.username)
	} else {
		v.Set("name", l.username)
	}
	return "https://feed-login.invalid/?" + v.Encode()
}

// feedOrigin is the HTTPS host and port that a feed address is requested from.
func feedOrigin(raw string) string {
	u, e := url.Parse(raw)
	if e != nil {
		return ""
	}
	return requestOrigin(httpsLocator(u))
}

func requestOrigin(u *url.URL) string {
	if u == nil || u.Scheme != "https" || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

type originLogin struct {
	feedLogin
	origin string
}

type originLoginKey struct{}

// authorize adds the login to a request for its own origin. Every redirect hop
// is decided anew after inherited headers were removed.
func (l *originLogin) authorize(req *http.Request) {
	if l != nil && l.origin != "" && requestOrigin(req.URL) == l.origin {
		req.SetBasicAuth(l.username, l.password)
	}
}

func withFeedLogin(client HTTPClient, locator string, login *feedLogin) HTTPClient {
	if !login.valid() {
		return client
	}
	bound := &originLogin{*login, feedOrigin(locator)}
	switch c := client.(type) {
	case *checkedClient:
		copy := *c
		copy.login = bound
		return &copy
	case *testableContextClient:
		copy := *c
		copy.login = bound
		return &copy
	}
	return client
}

func loadFeedLogin(ctx context.Context, q catalogueQuery, podcast string) (*feedLogin, error) {
	var l feedLogin
	e := q.QueryRowContext(ctx, `SELECT username,password FROM feed_credentials WHERE podcast_id=?`, podcast).Scan(&l.username, &l.password)
	if e == sql.ErrNoRows {
		return nil, nil
	}
	return &l, e
}

// forgetRefusals is for a new address or login, before the answers to the former
// one are deleted. A refusal is no longer the reason then, and the address of the
// thing itself was never the problem. Nothing is known until it is asked for again.
// If the feed is refused then too, that is news, because it was just changed.
func forgetRefusals(ctx context.Context, tx *sql.Tx, podcast string) error {
	if e := acknowledgementTimes.keep(ctx, tx, podcast); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `DELETE FROM acknowledged_problems WHERE podcast_id=? AND kind=? AND cause=?`, podcast, problemFeed, causeRefused); e != nil {
		return e
	}
	const refused = `UPDATE %[1]s SET %[2]s='stale' WHERE podcast_id=?1 AND %[2]s='blocked' AND EXISTS(SELECT 1 FROM server_answers a WHERE a.podcast_id=?1 AND a.kind='%[3]s' AND a.subject=%[4]s AND a.status IN (401,403))`
	for _, v := range []struct{ table, column, kind, subject string }{
		{"podcasts", "feed_failure_state", problemFeed, "''"}, {"podcasts", "cover_failure_state", problemCover, "''"},
		{"episodes", "acquisition_failure_state", problemEpisode, "episode_id"},
		{"companion_assets", "failure_state", problemExtra, "asset_id"}, {"companion_declarations", "failure_state", problemExtra, "declaration_id"},
	} {
		if _, e := tx.ExecContext(ctx, fmt.Sprintf(refused, v.table, v.column, v.kind, v.subject), podcast); e != nil {
			return e
		}
	}
	return nil
}

// storeFeedLogin replaces or, with nil, removes the login. The evidence of an
// earlier login stays, like that of an earlier feed address.
func storeFeedLogin(ctx context.Context, tx *sql.Tx, podcast string, login *feedLogin) error {
	if e := forgetRefusals(ctx, tx, podcast); e != nil {
		return e
	}
	// What the server refused so far says nothing about the new access. What it
	// doesn't have stays noted until it is asked again.
	if _, e := tx.ExecContext(ctx, `DELETE FROM server_answers WHERE podcast_id=? AND NOT (kind IN (?,?) AND status IN (404,410))`, podcast, problemCover, problemExtra); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `DELETE FROM feed_credentials WHERE podcast_id=?`, podcast); e != nil || login == nil {
		return e
	}
	if !login.valid() {
		return errSettings
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO feed_credentials(podcast_id,username,password) VALUES(?,?,?)`, podcast, login.username, login.password); e != nil {
		return e
	}
	return retainLocatorRole(ctx, tx, podcast, map[string]bool{login.evidence(): true}, locatorRoleFeed)
}

// feedLoginForm reads the optional pair of fields. Both empty means no login.
func feedLoginForm(r *http.Request) (*feedLogin, int, bool) {
	fields := 0
	var l feedLogin
	for name, dst := range map[string]*string{"feed_username": &l.username, "feed_password": &l.password} {
		if v, supplied := r.PostForm[name]; supplied {
			if len(v) != 1 {
				return nil, 0, false
			}
			*dst = v[0]
			fields++
		}
	}
	if l == (feedLogin{}) {
		return nil, fields, true
	}
	return &l, fields, l.valid()
}

// handleFeedLogin stores or removes the login. The accepted snapshot is
// refreshed under the new access.
func (app *App) handleFeedLogin(w http.ResponseWriter, r *http.Request) {
	app.editExpected(w, r, func(m *PodcastMeta) (bool, error) {
		login, _, ok := feedLoginForm(r)
		switch {
		case !ok:
			return false, errSettings
		case field(r, "action") == "save" && login != nil:
		case field(r, "action") == "remove" && login == nil:
			if !m.FeedLogin {
				return false, nil
			}
		default:
			return false, errSettings
		}
		m.newLogin, m.loginChanged = login, true
		return true, nil
	})
}
