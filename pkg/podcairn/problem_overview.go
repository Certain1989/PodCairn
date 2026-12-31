package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const problemPageSize = 20

type problemCategory struct{ Key, Label, Unit, Integrity string }

// Counted is the number with its unit.
func (k problemCategory) Counted(n int64) string {
	return counted(int(n), strings.TrimSuffix(k.Unit, "s"), k.Unit)
}

var problemCategories = []problemCategory{
	{"degraded", "Podcasts with a problem", "podcasts", ""},
	{"missing", "Missing audio", "episodes", "Missing"},
	{"damaged", "Damaged audio", "episodes", "Damaged"},
	{"cover", "Cover image", "podcasts", ""},
	{"unreadable", "Unreadable audio", "episodes", "Unreadable"},
	{"ambiguous", "Unclear audio files", "episodes", "Ambiguous"},
	{"held", "Episodes held back", "episodes", "Held"},
	{"changed", "Changed by the publisher", "episodes", ""},
	{"credentials", "RSS logins to approve", "logins", ""},
	{"stale", "Verification due", "episodes", "Stale"},
	{"unchecked", "Not verified yet", "episodes", "Unchecked"},
	{"protected", "Kept but not published", "episodes", ""},
	{"incomplete", "Missing extras", "extras", ""},
	{"unavailable", "Not available from the publisher", "items", ""},
	{"companion-damaged", "Damaged extras", "extras", ""},
	{"companion-stale", "Extras due for verification", "extras", ""},
	{"companion-unchecked", "Extras not verified yet", "extras", ""},
	{"conflict", "Unclear or damaged feed entries", "records", ""},
	{"unknown", "Files PodCairn doesn’t know", "files", ""},
	{"recovery", "Unfinished repairs", "records", ""},
	{"refresh", "Feed can’t be reached", "podcasts", ""},
	{"upstream", "Other downloads being retried", "podcasts", ""},
	{"actionable", "Lasting problems", "problems", ""},
	{"acknowledged", "Acknowledged", "problems", ""},
}

type problemCounter struct {
	problemCategory
	Count    int
	Link     string
	Selected bool
}
type problemArchive struct {
	Meta                                  PodcastMeta
	Integrity                             archiveStatus
	Issues                                []problemCounter
	NotificationIncidents                 []notificationIncidentView
	Failed, FeedRetry, OtherRetry, Polled bool
	FeedProblem                           string
	LastPoll, RetryUntil                  time.Time
	State, NextAction, NextActionKind     string
	Sentences                             []problemSentence
	NotOffered                            []problemSentence // what the publisher doesn't have, apart from the problems
	CoverGone                             int               // 1 if the publisher doesn't have the cover
	Repeated                              bool              // the page shows this podcast before
	NeedsOwner                            bool
	BrokenID, BrokenTitle                 string // the one episode with a file problem, if exactly one
	id                                    string
	AccessEnded                           bool // the server has refused the feed for days
	AccessRefusedSince                    time.Time
	items                                 []problemItem     // read together with the names
	titles                                map[string]string // of episodes that are the only one of their kind
}
type problemOverview struct {
	liveView
	CSRF, Issue, Next, First, Label           string
	Labels                                    []labelOption
	Total, Matching, Affected, UnknownStaging int
	RootIncomplete, StagingIncomplete         bool
	Counters                                  []problemCounter
	Owner, Waiting                            []problemArchive // the two groups of this page
	NotificationIncidents                     []notificationIncidentView
	NotificationUnavailable                   bool
	RestoreReview                             restoreReviewProjection
	LabelLinks                                []labelLink
	OwnerCount                                int // podcasts that wait for the owner, on all pages
	continued                                 bool
}

func (p problemArchive) count(key string) int {
	a := p.Integrity
	switch key {
	case "actionable":
		return len(p.NotificationIncidents)
	case "acknowledged":
		return a.Known.Total - a.Known.Gone
	case "degraded":
		if a.Health == "Degraded" {
			return 1
		}
	case "missing":
		return a.Missing
	case "damaged":
		return a.Damaged
	case "cover":
		if a.CoverStatus != "" && a.CoverStatus != "verified" {
			return 1
		}
	case "unreadable":
		return a.Unreadable
	case "ambiguous":
		return a.Ambiguous
	case "held":
		return a.Held
	case "pending": // no category, but a list
		return a.Pending
	case "changed":
		return a.ChangedAudio
	case "credentials":
		return a.Choices - a.ChangedAudio
	case "stale":
		return a.Stale
	case "unchecked":
		return a.Unchecked
	case "protected":
		return a.Protected
	case "incomplete":
		return a.CompanionIncomplete
	case "unavailable":
		return a.CompanionGone + p.CoverGone + a.Known.Gone
	case "companion-damaged":
		return a.CompanionDamaged
	case "companion-stale":
		return a.CompanionStale
	case "companion-unchecked":
		return a.CompanionUnchecked
	case "conflict":
		return a.Conflicts
	case "unknown":
		return a.UnknownPaths
	case "recovery":
		return a.Preview + a.RepairPending + a.CleanupPending + a.IntentHeld
	case "refresh":
		if p.Failed || p.FeedRetry {
			return 1
		}
	case "upstream":
		if p.OtherRetry {
			return 1
		}
	}
	return 0
}
func problemLink(issue, after string, labels ...string) string {
	q := url.Values{}
	if len(labels) > 0 && labels[0] != "" {
		q.Set("label", labels[0])
	}
	if issue != "" {
		q.Set("issue", issue)
	}
	if after != "" {
		q.Set("after", after)
	}
	if len(q) == 0 {
		return "/problems"
	}
	return "/problems?" + q.Encode()
}

// readProblemOverview reads each podcast consistently, but not all of them at
// one moment. The archive keeps working while the page is read, and starting
// over after every change would never finish a large one.
func readProblemOverview(ctx context.Context, app *App, issue, after string, labels ...string) (problemOverview, error) {
	label := ""
	if len(labels) > 0 {
		label = labels[0]
	}
	v := problemOverview{Issue: issue, liveView: newLiveView(false), First: problemLink(issue, "", label), Label: label}
	v.continued = after != ""
	validIssue := issue == ""
	waiting, afterID, validAfter := parseProblemAfter(after)
	pager := problemPager{waiting: waiting, after: afterID}
	for _, k := range problemCategories {
		validIssue = validIssue || issue == k.Key
		v.Counters = append(v.Counters, problemCounter{problemCategory: k, Link: problemLink(k.Key, "", label), Selected: issue == k.Key})
	}
	if !validLabelFilter(label) || !validIssue || !validAfter {
		return v, errSettings
	}
	c := app.Roots.catalogue
	var reviewErr error
	v.RestoreReview, reviewErr = readRestoreReview(ctx, app.Roots)
	if reviewErr != nil {
		return v, reviewErr
	}
	s := managementCapture{c: c}
	var e error
	v.Labels, e = labelOptions(ctx, &s, label)
	if e != nil {
		return v, e
	}
	v.LabelLinks = labelLinks(v.Labels, func(id string) string { return problemLink(issue, "", id) })
	queued := context.WithValue(ctx, catalogueQueuedContext{}, true)
	if e := c.read(queued, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM staging_holds`).Scan(&v.UnknownStaging)
	}); e != nil {
		return v, e
	}
	v.RootIncomplete = app.Roots.rootInventoryIncomplete.Load()
	v.StagingIncomplete = app.Roots.stagingInventoryIncomplete.Load()
	var cursor string
	for {
		var ids []string
		if e := c.read(queued, func(q *sql.Conn) error {
			var e error
			ids, e = labelIDPage(ctx, q, cursor, label, subscriptionPageSize)
			return e
		}); e != nil {
			return problemOverview{}, e
		}
		for _, id := range ids {
			cursor = id
			p, e := readStableProblemArchive(ctx, app, id, v.Observed, false)
			if errors.Is(e, sql.ErrNoRows) {
				continue // deleted meanwhile
			}
			if e != nil {
				return problemOverview{}, e
			}
			v.Total++
			for i, k := range problemCategories {
				v.Counters[i].Count += p.count(k.Key)
			}
			if len(p.Issues) == 0 {
				continue
			}
			v.Affected++
			if issue != "" && p.count(issue) == 0 {
				continue
			}
			v.Matching++
			p.describe()
			if p.NeedsOwner {
				v.OwnerCount++
			}
			pager.add(p)
		}
		if len(ids) < subscriptionPageSize {
			break
		}
	}
	var next string
	if v.Owner, v.Waiting, next = pager.page(); next != "" {
		v.Next = problemLink(issue, next, label)
	}
	// Checking which names may be shown reads all private values of a podcast,
	// so only the podcasts on this page are read with their names.
	for _, rows := range []*[]problemArchive{&v.Owner, &v.Waiting} {
		named := (*rows)[:0]
		for _, row := range *rows {
			p, e := readStableProblemArchive(ctx, app, row.id, v.Observed, true)
			if errors.Is(e, sql.ErrNoRows) || e == nil && len(p.Issues) == 0 {
				continue // deleted or settled meanwhile
			}
			if e != nil {
				return problemOverview{}, e
			}
			p.describe()
			named = append(named, p)
		}
		*rows = named
	}
	return v, ctx.Err()
}

// readStableProblemArchive reads one podcast as of one moment. sql.ErrNoRows
// means that the podcast is gone.
func readStableProblemArchive(ctx context.Context, app *App, id string, now time.Time, names bool) (problemArchive, error) {
	c := app.Roots.catalogue
	p, e := captureStable(ctx, c, func(ctx context.Context, s *managementCapture) (problemArchive, error) {
		return readProblemArchive(ctx, app, s, id, now, names)
	})
	if errors.Is(e, sql.ErrNoRows) {
		exists := true
		if e := c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?)`, id).Scan(&exists)
		}); e != nil {
			return p, e
		}
		if exists {
			return p, errCatalogue
		}
	}
	return p, e
}

// readProblemArchive reads the recorded state of one podcast. Without names,
// its title and that of an episode stay the general ones.
func readProblemArchive(ctx context.Context, app *App, s *managementCapture, id string, now time.Time, names bool) (problemArchive, error) {
	var p problemArchive
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	var m PodcastMeta
	var e error
	if names {
		if m, e = s.metadata(ctx, id); e != nil {
			return p, e
		}
	}
	e = s.read(ctx, func(q *sql.Conn) error {
		var e error
		if !names {
			if m, e = managementMeta(ctx, q, id); e == nil {
				_, e = catalogueMetadataPolicy(ctx, q, id, &m)
			}
			if e != nil {
				return e
			}
		}
		p.Integrity, e = readArchiveStatus(ctx, q, id, now, m.Invalid || (m.MetadataHistoryUnknown && !m.MetadataContextRestricted), app.Roots.catalogue.freshness())
		if e != nil {
			return e
		}
		if e = q.QueryRowContext(ctx, `SELECT count(*) FROM podcasts WHERE podcast_id=?1 AND cover_failures>0 AND image_url!='' AND `+goneAnswerSQL("?1", problemCover, "''", "cover_failure_state"), id).Scan(&p.CoverGone); e != nil {
			return e
		}
		var retry int64
		if e = q.QueryRowContext(ctx, `SELECT coalesce(max(operation IN ('feed','server')),0),coalesce(max(operation IN ('media','server') OR operation='cover' AND ?2=0),0),coalesce(max(retry_at),0) FROM upstream_retry WHERE podcast_id=?1`, id, p.CoverGone).Scan(&p.FeedRetry, &p.OtherRetry, &retry); e != nil {
			return e
		}
		if retry > 0 {
			p.RetryUntil = time.UnixMilli(retry).UTC()
		}
		if open := p.Integrity.open(); open.Missing+open.Damaged+open.Unreadable == 1 {
			if p.BrokenID, p.BrokenTitle, e = readBrokenEpisode(ctx, q, &m, id); e != nil {
				return e
			}
		}
		if e = p.readItems(ctx, q, &m, id, now, names); e != nil {
			return e
		}
		p.NotificationIncidents, _, e = readNotificationViews(ctx, q, id, false)
		return e
	})
	if e != nil {
		return p, e
	}
	p.Meta, p.id = publicMeta(m), id
	p.State = subscriptionState(m)
	p.LastPoll, p.Polled, p.Failed = app.Heartbeat.observation(id)
	p.FeedProblem = app.Heartbeat.FeedProblem(id, app.budgets.effective())
	p.NextActionKind, p.NextAction = problemActionProjection(p.Integrity, m.Deleting, m.Paused, m.Retired, p.Failed, p.FeedRetry, p.OtherRetry)
	for _, k := range problemCategories {
		n := p.count(k.Key)
		if n == 0 {
			continue
		}
		link := "/podcasts/" + p.Meta.Slug
		if problemDetailQuery(k.Key) != "" {
			link = problemDetailLink(p.Meta.Slug, k.Key, 0)
		} else if k.Integrity != "" {
			link = explorerFilters{Archive: p.Meta.Slug, Integrity: k.Integrity, Sort: "date"}.link()
		}
		p.Issues = append(p.Issues, problemCounter{problemCategory: k, Count: n, Link: link})
	}
	return p, nil
}

// readItems reads the single problems behind the counts. The list of all
// podcasts needs only the state of the access.
func (p *problemArchive) readItems(ctx context.Context, q *sql.Conn, m *PodcastMeta, id string, now time.Time, names bool) error {
	limit, _, at := accessLimits(now)
	var since sql.NullInt64
	if e := q.QueryRowContext(ctx, `SELECT `+endedAccessSQL("?1", "?2", "?3")+`,(SELECT first_at FROM server_answers WHERE podcast_id=?1 AND kind='feed' AND subject='')`, id, limit, at).Scan(&p.AccessEnded, &since); e != nil || !names {
		return e
	}
	p.AccessRefusedSince = catalogueTime(since)
	acknowledged, e := readAcknowledgements(ctx, q, id)
	if e != nil {
		return e
	}
	known := knownProblems{}
	if known.items, e = readProblemItems(ctx, q, id, now); e != nil {
		return e
	}
	matchAcknowledgements(&known, acknowledged)
	if p.items = known.items; p.items == nil {
		p.items = []problemItem{}
	}
	p.titles, e = readProblemTitles(ctx, q, m, p.items)
	return e
}

func problemActionProjection(integrity archiveStatus, deleting, paused, retired, failed, feedRetry, otherRetry bool) (kind, next string) {
	switch {
	case deleting:
		return "inspect-deletion", "Look at the deletion on the podcast’s page"
	case integrity.RepairPending+integrity.CleanupPending+integrity.Preview+integrity.IntentHeld > 0:
		return "inspect-recovery", "Look at the unfinished repair or download on the podcast’s page"
	case integrity.CoverStatus != "" && integrity.CoverStatus != "verified":
		return "review-cover", "Look at the cover, or verify the podcast’s files"
	case integrity.Missing+integrity.Damaged+integrity.Unreadable+integrity.Ambiguous+integrity.Unchecked+integrity.Stale+integrity.CompanionDamaged+integrity.CompanionStale+integrity.CompanionUnchecked > 0:
		return "verify-integrity", "Look at the affected episodes, or verify the podcast’s files"
	case retired:
		return "review-retired-policy", "The podcast is unsubscribed; look at what is archived before you subscribe again"
	case failed || feedRetry || otherRetry:
		if paused {
			return "review-paused-retry", "The podcast is paused; look at the failed downloads before you resume it"
		}
		return "refresh-if-eligible", "Look at the failed downloads; PodCairn tries again by itself"
	case paused:
		return "review-paused-policy", "The podcast is paused; check its settings before you resume it"
	case integrity.Skipped+integrity.SelectionSkipped > 0:
		return "review-skipped-scope", "Look at the skipped episodes before you change the filters"
	default:
		return "inspect-status", "Look at the podcast’s page"
	}
}
func (app *App) handleProblemOverview(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		http.Error(w, "This filter can’t be used. Start again from the unfiltered list.", 400)
		return
	}
	if q.Has("archive") {
		app.handleProblemDetail(w, r, q)
		return
	}
	for k, v := range q {
		if (k != "issue" && k != "after" && k != "label") || len(v) != 1 {
			http.Error(w, "This filter can’t be used. Start again from the unfiltered list.", 400)
			return
		}
	}
	v, e := readProblemOverview(r.Context(), app, q.Get("issue"), q.Get("after"), q.Get("label"))
	if e != nil {
		switch {
		case errors.Is(e, errSettings):
			http.Error(w, "This filter can’t be used. Start again from the unfiltered list.", 400)
		default:
			app.unavailablePage(w, r, "The list of problems could not be read.")
		}
		return
	}
	v.CSRF = csrfToken(r)
	if e = app.Roots.catalogue.read(r.Context(), func(q *sql.Conn) error {
		var e error
		v.NotificationIncidents, _, e = readNotificationViews(r.Context(), q, "", false)
		return e
	}); e != nil {
		v.NotificationUnavailable = true
	}
	app.render(w, r, "problems.html", v)
}
