package podcairn

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

type snapshotDay struct {
	Value    int
	Name     string
	Selected bool
}
type snapshotPage struct {
	CSRF        string
	PolicyToken string
	snapshotSchedule
	Clock                           string
	Days                            []snapshotDay
	NextUTC, AttemptUTC, SuccessUTC time.Time
	Available, PolicyPage           bool
	Unfinished                      bool
	ResultText                      string
	liveView
}

func (app *App) handleSnapshotPolicy(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	policyPage := r.URL.Path == "/settings/backups"
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		s, e := loadSnapshotSchedule(r.Context(), app.Roots.catalogue)
		if e != nil {
			app.unavailablePage(w, r, "The state of the backups could not be read.")
			return
		}
		data := snapshotPage{CSRF: csrfToken(r), snapshotSchedule: s, PolicyToken: s.snapshotPolicy.token(), Clock: fmt.Sprintf("%02d:%02d", s.Minute/60, s.Minute%60), NextUTC: catalogueTime(s.Next), AttemptUTC: catalogueTime(s.Attempt), SuccessUTC: catalogueTime(s.Success), Available: app.backup != nil, PolicyPage: policyPage, ResultText: snapshotResultText(s.Result), liveView: newLiveView(s.Result == "running")}
		if e = app.Roots.catalogue.read(r.Context(), func(q *sql.Conn) (e error) {
			data.Unfinished, e = snapshotUnfinished(r.Context(), q)
			return e
		}); e != nil {
			app.unavailablePage(w, r, "The state of the backups could not be read.")
			return
		}
		for i := 1; i <= 7; i++ {
			d := time.Weekday(i % 7)
			data.Days = append(data.Days, snapshotDay{int(d), d.String(), s.Weekdays&(1<<uint(d)) != 0})
		}
		page := "backup.html"
		if policyPage {
			page = "backup_policy.html"
		}
		app.render(w, r, page, data)
		return
	}
	if app.backup == nil {
		app.managementRefusal(w, r, "Backups are not available in this installation.", 503, r.URL.Path)
		return
	}
	// Strict complete form vocabulary; reject duplicate controls. No paths,
	// root identities, stored secrets or arbitrary file actions enter HTTP.
	action := field(r, "action")
	if !policyPage && action == "settings" {
		app.managementRefusal(w, r, "This can’t be done on this page.", 400, r.URL.Path)
		return
	}
	allowed := map[string]bool{"csrf": true, "action": true}
	if action == "settings" {
		for _, k := range []string{"enabled", "day", "clock", "zone", "keep", "policy-token"} {
			allowed[k] = true
		}
	} else if action == "now" {
		allowed["confirm"] = true
	}
	for k, v := range r.PostForm {
		if !allowed[k] || k != "day" && len(v) != 1 {
			http.Error(w, badRequestText, 400)
			return
		}
	}
	var e error
	switch action {
	case "settings":
		enabled := field(r, "enabled")
		if _, ok := r.PostForm["enabled"]; ok && enabled != "yes" {
			http.Error(w, "The backup schedule is incomplete or has a value that can’t be used. Check the days, the time and the number of copies.", 400)
			return
		}
		keep, ke := strconv.Atoi(field(r, "keep"))
		clock, ce := time.Parse("15:04", field(r, "clock"))
		mask := 0
		for _, v := range r.PostForm["day"] {
			d, de := strconv.Atoi(v)
			if de != nil || d < 0 || d > 6 || mask&(1<<uint(d)) != 0 {
				http.Error(w, "The backup days can’t be used. Choose them again.", 400)
				return
			}
			mask |= 1 << uint(d)
		}
		if ke != nil || ce != nil || len(field(r, "clock")) != 5 {
			http.Error(w, "The backup schedule is incomplete or has a value that can’t be used. Check the days, the time and the number of copies.", 400)
			return
		}
		expected := field(r, "policy-token")
		if _, err := hex.DecodeString(expected); len(expected) != 64 || err != nil {
			http.Error(w, "Tick the confirmation, then save the schedule again.", 400)
			return
		}
		e = app.backup.configure(r.Context(), snapshotPolicy{enabled == "yes", mask, clock.Hour()*60 + clock.Minute(), keep, field(r, "zone")}, time.Now(), expected)
	case "now":
		if field(r, "confirm") != "yes" {
			http.Error(w, "Tick the confirmation, then start the backup again.", 400)
			return
		}
		_, e = app.backup.start(r.Context(), time.Now(), true)
	case "cancel":
		if !app.backup.cancelAttempt() {
			e = errWriterBusy
		}
	default:
		http.Error(w, badRequestText, 400)
		return
	}
	if e != nil {
		switch {
		case errors.Is(e, errSnapshotPolicy):
			http.Error(w, "The backup schedule is incomplete or has a value that can’t be used. Check the days, the time and the number of copies.", 400)
		case errors.Is(e, errStaleSettings):
			app.managementRefusal(w, r, "The backup schedule changed in the meantime. Reload the page before saving again.", 409, r.URL.Path)
		case errors.Is(e, errWriterBusy):
			app.managementRefusal(w, r, "A backup is running. Cancel it or try again when it has finished.", 409, r.URL.Path)
		default:
			slog.Warn("the requested backup did not start", "reason", snapshotFailure(e))
			app.managementRefusal(w, r, "The backup could not be started. Check that a private directory is mounted at /backup.", 503, r.URL.Path)
		}
		return
	}
	http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
}
