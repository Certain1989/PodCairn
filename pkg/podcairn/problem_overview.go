package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"time"
)

const problemPageSize = 20

type problemCategory struct{ Key, Label, Unit, Integrity string }

var problemCategories = []problemCategory{
	{"degraded", "Degraded archives", "archives", ""},
	{"missing", "Missing audio", "episodes", "Missing"},
	{"damaged", "Damaged audio", "episodes", "Damaged"},
	{"cover", "Owned cover integrity", "archives", ""},
	{"unreadable", "Unreadable audio", "episodes", "Unreadable"},
	{"ambiguous", "Ambiguous or unstable audio", "episodes", "Ambiguous"},
	{"held", "Held episodes", "episodes", "Held"},
	{"stale", "Stale verification", "episodes", "Stale"},
	{"unchecked", "Unchecked verification", "episodes", "Unchecked"},
	{"protected", "Protected originals", "episodes", ""},
	{"incomplete", "Incomplete companion evidence", "observations", ""},
	{"companion-damaged", "Damaged, missing or unreadable companions", "assets", ""},
	{"companion-stale", "Stale companion verification", "assets", ""},
	{"companion-unchecked", "Unchecked companion verification", "assets", ""},
	{"conflict", "Identity conflicts or unresolved observations", "observations", ""},
	{"unknown", "Unknown or ambiguous paths", "observations", ""},
	{"recovery", "Repair / cleanup / held intents", "observations", ""},
	{"refresh", "Refresh failure or source retry", "archives", ""},
	{"upstream", "Other upstream retry", "archives", ""},
	{"actionable", "Actionable notification incidents", "incidents", ""},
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
	LastPoll, RetryUntil                  time.Time
	State, NextAction, NextActionKind     string
}
type problemOverview struct {
	CSRF, Issue, Next, First, Label           string
	Labels                                    []labelOption
	Observed                                  time.Time
	Total, Matching, Affected, UnknownStaging int
	RootIncomplete, StagingIncomplete         bool
	Counters                                  []problemCounter
	Rows                                      []problemArchive
	NotificationIncidents                     []notificationIncidentView
	NotificationUnavailable                   bool
	RestoreReview                             bool
	RestoreReviewUncertain                    bool
}

func (p problemArchive) count(key string) int {
	a := p.Integrity
	switch key {
	case "actionable":
		return len(p.NotificationIncidents)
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
	case "stale":
		return a.Stale
	case "unchecked":
		return a.Unchecked
	case "protected":
		return a.Protected
	case "incomplete":
		return a.CompanionIncomplete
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

func readProblemOverview(ctx context.Context, app *App, issue, after string, labels ...string) (problemOverview, error) {
	label := ""
	if len(labels) > 0 {
		label = labels[0]
	}
	v := problemOverview{Issue: issue, Observed: time.Now().UTC(), First: problemLink(issue, "", label), Label: label}
	validIssue := issue == ""
	for _, k := range problemCategories {
		validIssue = validIssue || issue == k.Key
		v.Counters = append(v.Counters, problemCounter{problemCategory: k, Link: problemLink(k.Key, "", label), Selected: issue == k.Key})
	}
	if !validLabelFilter(label) || !validIssue || after != "" && !validRootBinding(after) {
		return v, errSettings
	}
	c := app.Roots.catalogue
	var reviewErr error
	v.RestoreReview, v.RestoreReviewUncertain, reviewErr = restoredReviewState(ctx, app.Roots)
	if reviewErr != nil {
		return v, reviewErr
	}
	s, releaseCapture := beginManagementCapture(c)
	defer releaseCapture()
	var e error
	v.Labels, e = labelOptions(ctx, &s, label)
	if e != nil {
		return v, e
	}
	if e := s.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM staging_holds`).Scan(&v.UnknownStaging)
	}); e != nil {
		return v, e
	}
	v.RootIncomplete = app.Roots.rootInventoryIncomplete.Load()
	v.StagingIncomplete = app.Roots.stagingInventoryIncomplete.Load()
	var cursor, last string
	for {
		var ids []string
		if e := s.read(ctx, func(q *sql.Conn) error {
			var e error
			ids, e = labelIDPage(ctx, q, cursor, label, subscriptionPageSize)
			return e
		}); e != nil {
			return problemOverview{}, e
		}
		for _, id := range ids {
			cursor = id
			v.Total++
			p, e := readProblemArchive(ctx, app, &s, id, v.Observed)
			if e != nil {
				return problemOverview{}, e
			}
			for i, k := range problemCategories {
				n := p.count(k.Key)
				v.Counters[i].Count += n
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
			if len(p.Issues) == 0 {
				continue
			}
			v.Affected++
			if issue != "" && p.count(issue) == 0 {
				continue
			}
			v.Matching++
			if id <= after {
				continue
			}
			if len(v.Rows) < problemPageSize {
				v.Rows = append(v.Rows, p)
				last = id
			} else if v.Next == "" {
				v.Next = problemLink(issue, last, label)
			}
		}
		if len(ids) < subscriptionPageSize {
			break
		}
	}
	if e := s.check(ctx); e != nil {
		return problemOverview{}, e
	}
	return v, nil
}

// restoredReviewState exposes the durable restore seal as a review reminder.
// A malformed or mismatched marker remains visible and is never cleared here.
func restoredReviewState(ctx context.Context, r *archiveRoots) (pending, uncertain bool, result error) {
	if r == nil || r.config == nil {
		return false, true, nil
	}
	if pathExistsAt(r.config, ".restore-pending") {
		return true, true, nil
	}
	if pathExistsAt(r.config, restoreMarker) {
		b, err := privateInput(r.config, restoreMarker, 32)
		if err != nil || string(b) != r.id {
			return true, true, nil
		}
		return true, false, nil
	}
	if r.catalogue == nil {
		return false, true, nil
	}
	err := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var trustReview, pendingGrants, restoredHolds, pausedPolicies, notificationReview, backupScheduleReview int
		if e := q.QueryRowContext(ctx, `SELECT network_review_required,
EXISTS(SELECT 1 FROM rss_grants WHERE restore_pending=1),
(EXISTS(SELECT 1 FROM intents WHERE held_reason='restored-identity-unverified') OR EXISTS(SELECT 1 FROM deletion_intents WHERE held_reason='restored-identity-unverified') OR EXISTS(SELECT 1 FROM artwork_intents WHERE restored=1) OR EXISTS(SELECT 1 FROM protected_promotions WHERE restored=1) OR EXISTS(SELECT 1 FROM companion_file_intents WHERE restored=1) OR EXISTS(SELECT 1 FROM companion_file_repairs WHERE restored=1)),
EXISTS(SELECT 1 FROM podcasts WHERE paused=1),
EXISTS(SELECT 1 FROM notification_settings WHERE review_required=1),
EXISTS(SELECT 1 FROM catalogue_backup_policy WHERE retain_count>0 AND enabled=0)
FROM archive WHERE singleton=1`).Scan(&trustReview, &pendingGrants, &restoredHolds, &pausedPolicies, &notificationReview, &backupScheduleReview); e != nil {
			return e
		}
		pending = trustReview != 0 || pendingGrants != 0 || restoredHolds != 0 || pausedPolicies != 0 || notificationReview != 0 || backupScheduleReview != 0
		return nil
	})
	if err != nil {
		return false, true, err
	}
	return pending, false, nil
}

func readProblemArchive(ctx context.Context, app *App, s *managementCapture, id string, now time.Time) (problemArchive, error) {
	var p problemArchive
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	m, e := s.metadata(ctx, id)
	if e != nil {
		return p, e
	}
	p.Meta = publicMeta(m)
	p.State = subscriptionState(m)
	e = s.read(ctx, func(q *sql.Conn) error {
		var e error
		p.Integrity, e = readArchiveStatus(ctx, q, id, now, m.Invalid || (m.MetadataHistoryUnknown && !m.MetadataContextRestricted))
		if e != nil {
			return e
		}
		var retry int64
		if e = q.QueryRowContext(ctx, `SELECT coalesce(max(operation IN ('feed','server')),0),coalesce(max(operation IN ('media','cover','server')),0),coalesce(max(retry_at),0) FROM upstream_retry WHERE podcast_id=?`, id).Scan(&p.FeedRetry, &p.OtherRetry, &retry); e != nil {
			return e
		}
		if retry > 0 {
			p.RetryUntil = time.UnixMilli(retry).UTC()
		}
		p.NotificationIncidents, _, e = readNotificationViews(ctx, q, id, false)
		return e
	})
	if e != nil {
		return p, e
	}
	p.LastPoll, p.Polled, p.Failed = app.Heartbeat.observation(id)
	p.NextActionKind, p.NextAction = problemActionProjection(p.Integrity, m.Deleting, m.Paused, m.Retired, p.Failed, p.FeedRetry, p.OtherRetry)
	return p, nil
}

// problemNextAction is a presentation-only projection of already checked
// catalogue and retry observations. It never grants an action or suggests
// bypassing a held state.
func problemNextAction(p problemArchive, deleting, paused bool) string {
	_, next := problemActionProjection(p.Integrity, deleting, paused, p.Meta.Retired, p.Failed, p.FeedRetry, p.OtherRetry)
	return next
}

func problemActionProjection(integrity archiveStatus, deleting, paused, retired, failed, feedRetry, otherRetry bool) (kind, next string) {
	switch {
	case deleting:
		return "inspect-deletion", "Inspect deletion recovery on the archive page"
	case integrity.RepairPending+integrity.CleanupPending+integrity.Preview+integrity.IntentHeld > 0:
		return "inspect-recovery", "Inspect pending repair and recovery on the archive page"
	case integrity.CoverStatus != "" && integrity.CoverStatus != "verified":
		return "review-cover", "Inspect owned cover evidence or verify the archive"
	case integrity.Missing+integrity.Damaged+integrity.Unreadable+integrity.Ambiguous+integrity.Unchecked+integrity.Stale+integrity.CompanionDamaged+integrity.CompanionStale+integrity.CompanionUnchecked > 0:
		return "verify-integrity", "Inspect affected episodes or verify the archive"
	case retired:
		return "review-retired-policy", "Subscription is retired; review retained archive state before resuming"
	case failed || feedRetry || otherRetry:
		if paused {
			return "review-paused-retry", "Acquisition is paused; inspect recorded retry evidence before resuming"
		}
		return "refresh-if-eligible", "Inspect source and retry status; refresh when allowed"
	case paused:
		return "review-paused-policy", "Acquisition is paused; review archive policy before resuming"
	case integrity.Skipped+integrity.SelectionSkipped > 0:
		return "review-skipped-scope", "Review skipped episodes and archive filters before changing acquisition policy"
	default:
		return "inspect-status", "Inspect affected archive and recorded integrity details"
	}
}
func (app *App) handleProblemOverview(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		http.Error(w, "invalid problem filter", 400)
		return
	}
	if q.Has("archive") {
		app.handleProblemDetail(w, r, q)
		return
	}
	for k, v := range q {
		if (k != "issue" && k != "after" && k != "label") || len(v) != 1 {
			http.Error(w, "invalid problem filter", 400)
			return
		}
	}
	v, e := readProblemOverview(r.Context(), app, q.Get("issue"), q.Get("after"), q.Get("label"))
	if e != nil {
		switch {
		case errors.Is(e, errManagementChanged):
			http.Error(w, "catalogue changed; retry problem overview", 409)
		case errors.Is(e, errSettings):
			http.Error(w, "invalid problem filter", 400)
		default:
			http.Error(w, "complete problem overview unavailable; retry", 503)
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
