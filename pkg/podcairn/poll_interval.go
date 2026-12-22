package podcairn

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// pollChoices are the offered per-podcast check intervals, in minutes. The
// schema accepts any whole number of minutes up to a year.
var pollChoices = []struct {
	Minutes int
	Label   string
}{
	{5, "every 5 minutes"}, {15, "every 15 minutes"}, {30, "every 30 minutes"},
	{60, "every hour"}, {180, "every 3 hours"}, {360, "every 6 hours"}, {720, "every 12 hours"},
	{1440, "every day"}, {4320, "every 3 days"}, {10080, "every week"},
}

func validPollMinutes(n int) bool {
	return slices.ContainsFunc(pollChoices, func(c struct {
		Minutes int
		Label   string
	}) bool {
		return c.Minutes == n
	})
}

// PollLabel names the current choice.
func (m PodcastMeta) PollLabel() string {
	for _, c := range pollChoices {
		if c.Minutes == m.PollMinutes {
			return c.Label
		}
	}
	if m.PollMinutes == 0 {
		return "general setting"
	}
	return "every " + strconv.Itoa(m.PollMinutes) + " minutes"
}

type pollOption struct {
	Value    int
	Label    string
	Selected bool
}

// PollOptions lists the choices, including a stored value that is no longer offered.
func (m PodcastMeta) PollOptions() []pollOption {
	out := []pollOption{{0, "General setting", m.PollMinutes == 0}}
	if m.PollMinutes != 0 && !validPollMinutes(m.PollMinutes) {
		out = append(out, pollOption{m.PollMinutes, m.PollLabel(), true})
	}
	for _, c := range pollChoices {
		out = append(out, pollOption{c.Minutes, c.Label, c.Minutes == m.PollMinutes})
	}
	return out
}

// handlePollInterval sets how often this podcast's feed is checked. The choice
// affects scheduling only, so it neither invalidates the accepted snapshot nor
// waits for a running download.
func (app *App) handlePollInterval(w http.ResponseWriter, r *http.Request) {
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		minutes, e := strconv.Atoi(field(r, "poll_minutes"))
		if e != nil || minutes != 0 && !validPollMinutes(minutes) {
			return false, errSettings
		}
		if e = setPollMinutes(r.Context(), app.Roots.catalogue, expected, minutes); e == nil && app.scheduler != nil {
			app.scheduler.pollChanged()
		}
		return false, e
	})
}

func setPollMinutes(ctx context.Context, c *catalogue, expected bulkTarget, minutes int) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		m, e := managementMeta(ctx, tx, expected.ID)
		if e != nil {
			return e
		}
		if !matchesSettings(&m, expected) {
			return errStaleSettings
		}
		if m.Deleting {
			return errSettings
		}
		var v any
		if minutes != 0 {
			v = minutes
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET poll_minutes=? WHERE podcast_id=?`, v, expected.ID))
	})
}

// pollChanged makes the coordinator reconsider its tick after a podcast's
// interval changed.
func (s *archiveScheduler) pollChanged() {
	s.pollReview.Store(true)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pollTick is the time between polling passes: the general interval, or the
// shortest interval of a subscribed podcast where that is shorter.
func (s *archiveScheduler) pollTick(general time.Duration) time.Duration {
	var minutes sql.NullInt64
	ctx, cancel := context.WithTimeout(s.turnContext(), verificationTimeout)
	defer cancel()
	e := s.app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT min(poll_minutes) FROM podcasts WHERE retired=0`).Scan(&minutes)
	})
	if e != nil {
		slog.Warn("podcast check intervals unavailable", "reason", failureReason(e))
		return general
	}
	if minutes.Valid {
		return min(general, time.Duration(minutes.Int64)*time.Minute)
	}
	return general
}

// polledFeed records the pass that last refreshed a feed. It is process-local:
// after a restart every podcast is checked once.
type polledFeed struct {
	pass               time.Time
	generation, source uint64
}

// pollDue reports whether a podcast's own interval has elapsed. Passes are
// compared rather than request times, so a feed's place within a pass does not
// make it miss a turn. A settings or source change needs a new snapshot now,
// and a failed refresh is never recorded: its retry delay decides.
func (s *archiveScheduler) pollDue(id string, m *PodcastMeta, pass time.Time) bool {
	last, ok := s.polled[id]
	if !ok || last.generation != m.Generation || last.source != m.SourceGeneration {
		return true
	}
	every := s.pollInterval
	if m.PollMinutes != 0 {
		every = time.Duration(m.PollMinutes) * time.Minute
	}
	// Half a tick of tolerance absorbs a late or coalesced previous pass.
	return pass.Sub(last.pass) >= every-min(every, s.pollEvery)/2
}
