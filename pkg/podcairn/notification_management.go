package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

type notificationIncidentView struct {
	Rule, Label, State, Severity, Pending, Link string
	Count                                       int64
	First                                       time.Time
}
type notificationPage struct {
	liveView
	CSRF, Revision, Provider, Endpoint, Failure, TestResult                    string
	Enabled, Recovery, IncludeTitle, ReviewRequired, HasToken, CanTest, Paused bool
	LastSuccess, LastFailure, TestAttempt, BlockedUntil                        time.Time
	Incidents                                                                  []notificationIncidentView
	More                                                                       bool
	Notices                                                                    noticeSchedule
	NoticesTime                                                                string
}

func readNotificationViews(ctx context.Context, q catalogueQuery, scope string, all bool) ([]notificationIncidentView, bool, error) {
	query := `SELECT ` + notificationIncidentColumns + ` FROM notification_incidents WHERE ` + openIncidentSQL
	var args []any
	if !all {
		query += ` AND scope=? AND rule NOT IN ('decision','quiet','summary')` // not archive problems
		args = append(args, scope)
	}
	query += ` ORDER BY scope,rule LIMIT 21`
	rows, e := q.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, false, e
	}
	defer rows.Close()
	var out []notificationIncidentView
	for rows.Next() {
		v, e := scanNotificationIncident(rows)
		if e != nil {
			return nil, false, e
		}
		event := v.event()
		desc := incidentLabels[event.Category]
		link := "/problems"
		if v.scope != "" {
			link = "/podcasts/" + publicID(v.scope)
		} else {
			switch v.rule {
			case "storage":
				link = "/storage"
			case "snapshot":
				link = "/backup"
			case "scheduler", "verification":
				link = "/activity"
			}
		}
		out = append(out, notificationIncidentView{Rule: v.rule, Label: desc, State: v.state, Severity: event.Severity, Pending: v.pending, Link: link, Count: v.count, First: time.UnixMilli(v.first).UTC()})
	}
	return out[:min(len(out), 20)], len(out) > 20, rows.Err()
}
func (app *App) handleNotifications(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	c := app.Roots.catalogue
	ctx := r.Context()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		var view notificationPage
		e := c.read(ctx, func(q *sql.Conn) error {
			s, e := readNotificationSettings(ctx, q)
			if e != nil {
				return e
			}
			_, testErr := normalizeNotificationDestination(s.Destination)
			view = notificationPage{liveView: newLiveView(false), Notices: s.Notices, NoticesTime: fmt.Sprintf("%02d:%02d", s.Notices.Minute/60, s.Notices.Minute%60), CSRF: csrfToken(r), Revision: s.Revision, Provider: s.Destination.Provider, Endpoint: s.Destination.Endpoint, Failure: s.Failure, TestResult: s.TestResult, Enabled: s.Enabled, Recovery: s.Recovery, IncludeTitle: s.IncludeTitle, ReviewRequired: s.ReviewRequired, Paused: s.paused(time.Now()), HasToken: s.Destination.Token != "", CanTest: app.notifications != nil && app.notifications.ready.Load() && testErr == nil && !s.ReviewRequired, LastSuccess: catalogueTime(s.LastSuccess), LastFailure: catalogueTime(s.LastFailure), TestAttempt: catalogueTime(s.TestAttempt), BlockedUntil: catalogueTime(s.BlockedUntil)}
			view.Incidents, view.More, e = readNotificationViews(ctx, q, "", true)
			return e
		})
		if e != nil {
			app.unavailablePage(w, r, "The notification settings could not be read.")
			return
		}
		app.render(w, r, "notifications.html", view)
		return
	}
	action := field(r, "action")
	allowed := map[string]bool{"csrf": true, "action": true, "revision": true}
	if action == "save" {
		for _, k := range []string{"provider", "endpoint", "token", "credential", "enabled", "recovery", "include-title", "review", "confirm", "notices", "notices-time", "notices-zone"} {
			allowed[k] = true
		}
	} else if action != "test" {
		app.managementRefusal(w, r, badRequestText, 400, "/settings/notifications")
		return
	}
	for key, values := range r.PostForm {
		if !allowed[key] || len(values) != 1 {
			app.managementRefusal(w, r, badRequestText, 400, "/settings/notifications")
			return
		}
	}
	for _, key := range []string{"enabled", "recovery", "include-title", "review", "confirm"} {
		if values, ok := r.PostForm[key]; ok && values[0] != "yes" {
			app.managementRefusal(w, r, badRequestText, 400, "/settings/notifications")
			return
		}
	}
	var e error
	if action == "save" {
		if field(r, "confirm") != "yes" {
			e = errNotificationConfig
		} else {
			notices, ok := noticesFromForm(r)
			if !ok {
				app.managementRefusal(w, r, "Choose when to be told about waiting choices, with a time and an IANA timezone such as Europe/Berlin.", 400, "/settings/notifications")
				return
			}
			e = saveNotificationSettings(ctx, c, notificationSettingsChange{Notices: notices, Expected: field(r, "revision"), Provider: field(r, "provider"), Endpoint: field(r, "endpoint"), Token: field(r, "token"), CredentialAction: field(r, "credential"), Enabled: field(r, "enabled") == "yes", Recovery: field(r, "recovery") == "yes", IncludeTitle: field(r, "include-title") == "yes", Review: field(r, "review") == "yes"})
		}
		if e == nil {
			app.notifications.interrupt()
		}
	} else if app.notifications == nil || !app.notifications.ready.Load() {
		e = errWriterBusy
	} else {
		_, e = claimNotificationTest(ctx, c, field(r, "revision"), time.Now().UTC())
	}
	if e != nil {
		switch {
		case errors.Is(e, errNotificationPaused):
			app.managementRefusal(w, r, "The receiver asked for a pause. The notification settings show when it is over; send the test after that.", 429, "/settings/notifications")
		case errors.Is(e, errNotificationTestRate):
			w.Header().Set("Retry-After", "30")
			app.managementRefusal(w, r, "A test is on its way or was sent a moment ago. The notification settings show its result.", 429, "/settings/notifications")
		case errors.Is(e, errStaleSettings):
			app.managementRefusal(w, r, "The settings changed or have to be checked first. Reload the page before you continue.", 409, "/settings/notifications")
		case errors.Is(e, errNotificationConfig):
			app.managementRefusal(w, r, "These settings can’t be used. Check the https:// address, the token and the confirmation.", 400, "/settings/notifications")
		default:
			app.managementRefusal(w, r, "It is not certain that this was saved. Reload the page and look before you try again.", 503, "/settings/notifications")
		}
		return
	}
	http.Redirect(w, r, "/settings/notifications", http.StatusSeeOther)
}

// noticesFromForm returns nil when the form does not carry the choice.
func noticesFromForm(r *http.Request) (*noticeSchedule, bool) {
	mode := field(r, "notices")
	if mode == "" {
		return nil, len(r.PostForm["notices"]) == 0
	}
	at, e := time.Parse("15:04", field(r, "notices-time"))
	s := &noticeSchedule{Mode: mode, Minute: at.Hour()*60 + at.Minute(), Zone: field(r, "notices-zone")}
	return s, e == nil && s.valid()
}
