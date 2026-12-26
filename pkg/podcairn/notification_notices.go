package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Notices tell the operator that a decision is waiting or that a podcast has
// gone quiet. They are not archive problems: they are off unless chosen, have
// no recovery message, and an unchanged one is never sent again.
const (
	noticesOff   = "off"
	noticesEach  = "each"  // one message per podcast and occasion
	noticesDaily = "daily" // one summary a day, only when something is new

	decisionRule = "decision"
	quietRule    = "quiet"
	summaryRule  = "summary"
)

func noticeRule(rule string) bool {
	return rule == decisionRule || rule == quietRule || rule == summaryRule
}

type noticeSchedule struct {
	Mode   string
	Minute int
	Zone   string
}

func (s noticeSchedule) daily() snapshotPolicy {
	return snapshotPolicy{Weekdays: 127, Minute: s.Minute, Zone: s.Zone}
}

func (s noticeSchedule) valid() bool {
	_, e := s.daily().location()
	return e == nil && (s.Mode == noticesOff || s.Mode == noticesEach || s.Mode == noticesDaily)
}

// last is the most recent time a daily summary was due.
func (s noticeSchedule) last(now time.Time) (time.Time, error) {
	var last time.Time
	for at := now.Add(-73 * time.Hour); ; {
		next, e := s.daily().next(at)
		if e != nil {
			return last, e
		}
		if next.After(now) {
			return last, nil
		}
		last, at = next, next
	}
}

func readNoticeSchedule(ctx context.Context, q catalogueQuery) (noticeSchedule, error) {
	s := noticeSchedule{Mode: noticesOff}
	e := q.QueryRowContext(ctx, `SELECT notices,notices_minute,notices_zone FROM notification_settings WHERE singleton=1`).Scan(&s.Mode, &s.Minute, &s.Zone)
	if errors.Is(e, sql.ErrNoRows) {
		return s, nil
	}
	return s, e
}

// A choice that already reaches the operator as an archive problem, such as an
// unclear publisher identity, is left out here so that nothing is sent twice.
const waitingDecisionsSQL = `SELECT podcast_id,confirmed_at AS at,0 AS login FROM audio_changes INDEXED BY audio_change_open WHERE state='open' UNION ALL SELECT podcast_id,created_at,1 FROM rss_grants INDEXED BY rss_grants_restore_review WHERE restore_pending=1`

// Quiet times. A few long breaks are part of many podcasts, so the longest
// recent one counts, and nothing below the minimum is worth a notice.
const (
	quietEpisodes = 21
	quietNeeds    = 5
	quietMinimum  = 45 * 24 * time.Hour
)

type quietPodcast struct {
	last, since time.Time // newest episode; the moment the silence became unusual
	usual       time.Duration
}

// quietSince judges by the podcast's own rhythm. The dates come newest first.
func quietSince(dates []time.Time) (quietPodcast, bool) {
	if len(dates) < quietNeeds {
		return quietPodcast{}, false
	}
	gaps := make([]time.Duration, 0, len(dates)-1)
	for i := 1; i < len(dates); i++ {
		gaps = append(gaps, dates[i-1].Sub(dates[i]))
	}
	slices.Sort(gaps)
	usual := gaps[len(gaps)/2]
	limit := max(quietMinimum, 4*usual, gaps[len(gaps)-1]*3/2)
	return quietPodcast{last: dates[0], since: dates[0].Add(limit), usual: usual}, true
}

// readQuietPodcast reports nothing for a podcast that is paused, finished,
// failing to load, or was already quiet when it was added.
func readQuietPodcast(ctx context.Context, q catalogueQuery, id string, now time.Time) (*quietPodcast, error) {
	var active bool
	var added sql.NullInt64
	e := q.QueryRowContext(ctx, `SELECT paused=0 AND retired=0 AND held_reason IS NULL AND complete=0 AND feed_failures=0 AND coalesce(accepted_source_generation=source_generation AND accepted_generation=generation,0),added_at FROM podcasts WHERE podcast_id=?`, id).Scan(&active, &added)
	if errors.Is(e, sql.ErrNoRows) || e == nil && !active {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	rows, e := q.QueryContext(ctx, `SELECT published FROM episodes INDEXED BY episode_detail WHERE podcast_id=? AND coalesce(published,-62167219200001)>=0 ORDER BY coalesce(published,-62167219200001) DESC LIMIT ?`, id, quietEpisodes)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var dates []time.Time
	for rows.Next() {
		var ms int64
		if e = rows.Scan(&ms); e != nil {
			return nil, e
		}
		dates = append(dates, time.UnixMilli(ms).UTC())
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	v, ok := quietSince(dates)
	if !ok || v.since.After(now) || added.Valid && v.since.UnixMilli() <= added.Int64 {
		return nil, nil
	}
	return &v, nil
}

func readPodcastNotices(ctx context.Context, q catalogueQuery, id string, deleting bool, now time.Time, apply notificationObserver) error {
	s, e := readNoticeSchedule(ctx, q)
	if e != nil {
		return e
	}
	decision, quiet := notificationSuppressed, notificationSuppressed
	if s.Mode == noticesEach && !deleting {
		var count, newest int64
		if e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(max(at),0) FROM (`+waitingDecisionsSQL+`) WHERE podcast_id=?`, id).Scan(&count, &newest); e != nil {
			return e
		}
		if count > 0 {
			decision = notificationObservation{state: "active", severity: 1, count: count, evidence: newest}
		}
		v, e := readQuietPodcast(ctx, q, id, now)
		if e != nil {
			return e
		}
		if v != nil {
			quiet = notificationObservation{state: "active", severity: 1, count: 1, evidence: v.since.UnixMilli()}
		}
	}
	if e = apply(id, decisionRule, decision); e != nil {
		return e
	}
	return apply(id, quietRule, quiet)
}

// waitingNotice counts what waits for one podcast.
type waitingNotice struct {
	podcast   string
	decisions int64 // including the logins
	logins    int64
	quiet     bool
	due       bool // something arose in the asked period
}

// readWaitingNotices also marks what arose after one time and until another.
func readWaitingNotices(ctx context.Context, q catalogueQuery, now time.Time, after, until int64) (out []waitingNotice, e error) {
	rows, e := q.QueryContext(ctx, `SELECT podcast_id,count(*),sum(login),max(at>? AND at<=?) FROM (`+waitingDecisionsSQL+`) GROUP BY podcast_id`, after, until)
	if e != nil {
		return nil, e
	}
	index := map[string]int{}
	for rows.Next() {
		var v waitingNotice
		if e = rows.Scan(&v.podcast, &v.decisions, &v.logins, &v.due); e != nil {
			rows.Close()
			return nil, e
		}
		index[v.podcast] = len(out)
		out = append(out, v)
	}
	if e = errors.Join(rows.Err(), rows.Close()); e != nil {
		return nil, e
	}
	// Collected first: one connection serves one statement at a time here.
	var ids string
	if e = q.QueryRowContext(ctx, `SELECT json_group_array(podcast_id) FROM podcasts INDEXED BY podcast_operational_active WHERE paused=0 AND retired=0`).Scan(&ids); e != nil {
		return nil, e
	}
	var active []string
	if e = json.Unmarshal([]byte(ids), &active); e != nil {
		return nil, e
	}
	for _, id := range active {
		v, e := readQuietPodcast(ctx, q, id, now)
		if e != nil {
			return nil, e
		}
		if v == nil {
			continue
		}
		i, ok := index[id]
		if !ok {
			i = len(out)
			out = append(out, waitingNotice{podcast: id})
		}
		since := v.since.UnixMilli()
		out[i].quiet, out[i].due = true, out[i].due || since > after && since <= until
	}
	return out, nil
}

// readNoticeSummary observes the daily summary. Its evidence is the last due
// time it covered: a summary is new only when something arose since then.
func readNoticeSummary(ctx context.Context, q catalogueQuery, now time.Time, apply notificationObserver) error {
	s, e := readNoticeSchedule(ctx, q)
	if e != nil {
		return e
	}
	if s.Mode != noticesDaily {
		return apply("", summaryRule, notificationSuppressed)
	}
	due, e := s.last(now)
	if e != nil {
		return e
	}
	var covered sql.NullInt64
	if e = q.QueryRowContext(ctx, `SELECT evidence_at FROM notification_incidents WHERE scope='' AND rule='summary'`).Scan(&covered); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	waiting, e := readWaitingNotices(ctx, q, now, covered.Int64, due.UnixMilli())
	if e != nil {
		return e
	}
	if len(waiting) == 0 {
		return apply("", summaryRule, notificationSuppressed)
	}
	o := notificationObservation{state: "active", severity: 1, evidence: covered.Int64}
	fresh := false
	for _, v := range waiting {
		o.count += v.decisions
		if v.quiet {
			o.count++
		}
		fresh = fresh || v.due
	}
	if fresh && due.UnixMilli() > covered.Int64 {
		o.evidence = due.UnixMilli()
	} else if !covered.Valid {
		return nil // wait for the next due time
	}
	return apply("", summaryRule, o)
}

// noticeDetail is one podcast in a summary. The title is optional, as in
// every other message.
type noticeDetail struct {
	Title    string `json:"podcast,omitempty"`
	NewAudio int64  `json:"new_audio,omitempty"` // episodes
	Logins   int64  `json:"restored_logins,omitempty"`
	Quiet    bool   `json:"quiet,omitempty"`
}

const noticeDetailLimit = 20

func (w *notificationWorker) summaryDetails(ctx context.Context, s notificationSettings, now time.Time) (details []noticeDetail, podcasts int64, e error) {
	var waiting []waitingNotice
	if e = w.app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		waiting, e = readWaitingNotices(ctx, q, now, 0, 0)
		return e
	}); e != nil {
		return nil, 0, e
	}
	slices.SortStableFunc(waiting, func(a, b waitingNotice) int {
		if a.decisions != b.decisions {
			return int(min(max(b.decisions-a.decisions, -1), 1))
		}
		return strings.Compare(a.podcast, b.podcast)
	})
	for _, v := range waiting[:min(len(waiting), noticeDetailLimit)] {
		details = append(details, noticeDetail{Title: w.qualifiedTitle(s, v.podcast), NewAudio: v.decisions - v.logins, Logins: v.logins, Quiet: v.quiet})
	}
	return details, int64(len(waiting)), nil
}

func (v noticeDetail) line() string {
	title := v.Title
	if title == "" {
		title = "A podcast"
	}
	parts := decisionParts(v.NewAudio, v.Logins)
	if v.Quiet {
		parts = append(parts, "no new episode for much longer than usual")
	}
	return title + ": " + strings.Join(parts, ", ")
}

type quietView struct {
	Last  time.Time
	Usual int // days
}

func readQuietView(ctx context.Context, q catalogueQuery, id string) (*quietView, error) {
	v, e := readQuietPodcast(ctx, q, id, time.Now())
	if e != nil || v == nil {
		return nil, e
	}
	return &quietView{Last: v.last, Usual: max(1, int((v.usual+12*time.Hour)/(24*time.Hour)))}, nil
}
