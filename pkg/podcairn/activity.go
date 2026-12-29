package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"
)

const activityHistorySize = 32
const activityPageSize = 20
const activityActiveLimit = 16

type activityContextKey struct{}
type acquisitionObservation struct {
	Kind, Archive, Episode, Resource, State string
	Started, Receiving, Ended, Observed     time.Time
	Bytes, Declared                         int64
	Attempt                                 int
}

// Deliberately only non-secret identities, fixed categories and numeric
// observations. No request URLs, headers, upstream errors or raw titles.
type acquisitionActivity struct {
	mu                               sync.Mutex
	active                           map[*activityOperation]acquisitionObservation
	recent                           []acquisitionObservation
	omitted                          int
	nextTick, lastPass, finishedPass time.Time
	coordinator                      schedulerObservation
}
type activityOperation struct {
	owner   *acquisitionActivity
	omitted bool
}

// activityNames says for the log which podcast and episode the work is about.
func activityNames(ctx context.Context) (names []any) {
	op, _ := ctx.Value(activityContextKey{}).(*activityOperation)
	if op == nil {
		return nil
	}
	op.update(func(v *acquisitionObservation) {
		if v.Archive != "" {
			names = append(names, "podcast", v.Archive)
		}
		if v.Episode != "" {
			names = append(names, "episode", v.Episode)
		}
	})
	return names
}

func (a *acquisitionActivity) begin(ctx context.Context, kind, archive, episode string) (context.Context, *activityOperation) {
	op := &activityOperation{owner: a}
	a.mu.Lock()
	if len(a.active) >= activityActiveLimit {
		a.omitted++
		op.omitted = true
	} else {
		if a.active == nil {
			a.active = make(map[*activityOperation]acquisitionObservation)
		}
		v := acquisitionObservation{Kind: kind, Started: time.Now().UTC(), State: "Working", Declared: -1}
		if validRootBinding(archive) {
			v.Archive = publicID(archive)
		}
		if validRootBinding(episode) {
			v.Episode = episode
		}
		a.active[op] = v
	}
	a.mu.Unlock()
	return context.WithValue(ctx, activityContextKey{}, op), op
}
func (op *activityOperation) update(fn func(*acquisitionObservation)) {
	if op == nil {
		return
	}
	a := op.owner
	a.mu.Lock()
	defer a.mu.Unlock()
	if v, ok := a.active[op]; ok {
		before := v
		fn(&v)
		if v.Bytes != before.Bytes || v.State != before.State || v.Attempt != before.Attempt {
			a.coordinator.advance(time.Now())
		}
		a.active[op] = v
	}
}
func (op *activityOperation) finish(state string) {
	if op == nil {
		return
	}
	a := op.owner
	a.mu.Lock()
	defer a.mu.Unlock()
	if op.omitted {
		if a.omitted > 0 {
			a.omitted--
			op.omitted = false
		}
		return
	}
	v, ok := a.active[op]
	if !ok {
		return
	}
	delete(a.active, op)
	// A no-op companion/artwork pass is not a transfer outcome. Keep
	// useful history rather than displacing it with routine empty passes.
	if v.Attempt == 0 && state == activityNothingLeft {
		return
	}
	v.Ended = time.Now().UTC()
	v.State = state
	if len(a.recent) == activityHistorySize {
		copy(a.recent, a.recent[1:])
		a.recent = a.recent[:activityHistorySize-1]
	}
	a.recent = append(a.recent, v)
}

const (
	activityReceiving   = "Downloading"
	activityReceived    = "Downloaded, being checked"
	activityNothingLeft = "Finished, nothing left to download"
)

// Receives says that data is still arriving.
func (v acquisitionObservation) Receives() bool { return v.State == activityReceiving }

func activityOutcome(e error, success string) string {
	if e == nil {
		return success
	}
	return "Not finished: " + failureText(failureReason(e))
}
func activityResource(ctx context.Context, kind, episode string) {
	op, _ := ctx.Value(activityContextKey{}).(*activityOperation)
	op.update(func(v *acquisitionObservation) {
		switch kind {
		case "artwork", "chapters", "transcript", "notes", "chapter-art", noteImageKind, "audio", "wavpack-correction":
			v.Resource = kind
		}
		if validRootBinding(episode) {
			v.Episode = episode
		}
	})
}

// The observer is outside the checked/bounded body. It observes exactly
// what the acquisition caller reads without changing framing, cancellation,
// deadlines, byte limits, close behavior or the publication decision.
func observeAcquisitionResponse(ctx context.Context, r *http.Response) {
	op, _ := ctx.Value(activityContextKey{}).(*activityOperation)
	if op == nil || r == nil || r.Body == nil || r.StatusCode != http.StatusOK {
		return
	}
	if _, ok := r.Body.(*observedAcquisitionBody); ok {
		return
	}
	length := r.ContentLength
	if length <= 0 || r.Uncompressed {
		length = -1
	}
	op.update(func(v *acquisitionObservation) {
		v.Attempt++
		v.Receiving = time.Now().UTC()
		v.Bytes = 0
		v.Declared = length
		v.State = activityReceiving
	})
	r.Body = &observedAcquisitionBody{ReadCloser: r.Body, op: op}
}

type observedAcquisitionBody struct {
	io.ReadCloser
	op *activityOperation
}

func (b *observedAcquisitionBody) Read(p []byte) (int, error) {
	n, e := b.ReadCloser.Read(p)
	b.op.update(func(v *acquisitionObservation) {
		if n > 0 {
			v.Bytes += int64(n)
		}
		if v.Declared >= 0 && v.Bytes > v.Declared {
			v.Declared = -1
		}
		if e != nil {
			if e == io.EOF {
				v.State = activityReceived
			} else {
				v.State = "Download interrupted"
				v.Declared = -1
			}
		}
	})
	return n, e
}
func (b *observedAcquisitionBody) Close() error {
	e := b.ReadCloser.Close()
	b.op.update(func(v *acquisitionObservation) {
		if e != nil {
			v.State = "The download did not end cleanly"
			v.Declared = -1
		} else if v.State == activityReceiving {
			v.State = activityReceived
		}
		if v.Declared >= 0 && v.Declared != v.Bytes {
			v.Declared = -1
		}
	})
	return e
}
func (a *acquisitionActivity) tick(next time.Time) {
	a.mu.Lock()
	a.nextTick = next.UTC()
	a.mu.Unlock()
}
func (a *acquisitionActivity) pass(started bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if started {
		a.lastPass = time.Now().UTC()
	} else {
		a.finishedPass = time.Now().UTC()
	}
}

// Only an HTTP-declared (not integrity-proven) length is known during
// receipt. A percentage is advisory; completion is always a separate state.
func (v acquisitionObservation) Percent() int {
	if v.Declared <= 0 {
		return 0
	}
	return int(100 * float64(v.Bytes) / float64(v.Declared))
}
func (v acquisitionObservation) AverageRate() int64 {
	if v.State != activityReceiving || v.Receiving.IsZero() || v.Observed.Sub(v.Receiving) < time.Second {
		return 0
	}
	return int64(float64(v.Bytes) / v.Observed.Sub(v.Receiving).Seconds())
}

type activityJob struct{ ID, Kind, State, Back string }
type activityLive struct {
	Observed, NextTick, LastPass, FinishedPass time.Time
	Running, Recent                            []acquisitionObservation
	Jobs                                       []activityJob
	Omitted, OtherRepairJobs                   int
}

func (a *acquisitionActivity) snapshot() activityLive {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := activityLive{Observed: time.Now().UTC(), NextTick: a.nextTick, LastPass: a.lastPass, FinishedPass: a.finishedPass, Omitted: a.omitted}
	for _, x := range a.active {
		x.Observed = v.Observed
		v.Running = append(v.Running, x)
	}
	sort.Slice(v.Running, func(i, j int) bool { return v.Running[i].Started.Before(v.Running[j].Started) })
	for i := len(a.recent) - 1; i >= 0; i-- {
		v.Recent = append(v.Recent, a.recent[i])
	}
	return v
}
func (app *App) activityLive(authority string) activityLive {
	v := app.activity.snapshot()
	s := app.scheduler
	if s == nil {
		return v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Active/queued jobs and the scheduler's bounded completion window.
	// Never copy schedulerJob objects (private locators) or repair reports.
	// Repair details and job IDs remain scoped to their original session.
	job := func(id, state string) (activityJob, bool) {
		info := s.navigation[id]
		if repair, ok := s.repairViews[id]; ok {
			if authority == "" || repair.spec.authority != authority {
				if state == "queued" || state == "running" {
					v.OtherRepairJobs++
				}
				return activityJob{}, false
			}
			info.kind = "Repair"
			info.back = "/podcasts/" + publicID(repair.podcast)
		}
		return activityJob{id, info.kind, state, info.back}, true
	}
	for id, state := range s.status {
		if state == "queued" || state == "running" {
			if j, ok := job(id, state); ok {
				v.Jobs = append(v.Jobs, j)
			}
		}
	}
	sort.Slice(v.Jobs, func(i, j int) bool {
		if v.Jobs[i].State != v.Jobs[j].State {
			return v.Jobs[i].State == "running"
		}
		return v.Jobs[i].ID < v.Jobs[j].ID
	})
	for i := len(s.completed) - 1; i >= 0; i-- {
		id := s.completed[i]
		if j, ok := job(id, s.status[id]); ok {
			v.Jobs = append(v.Jobs, j)
		}
	}
	return v
}

type activityArchive struct {
	Meta                                            PodcastMeta
	State, MediaOutcome                             string
	Pending, Held, CompanionPending, CompanionRetry int
	LastPoll                                        time.Time
	Polled, Failed                                  bool
	Retries                                         []activityRetry
}
type activityRetry struct {
	Operation string
	At        time.Time
	Failures  int
}
type activityView struct {
	liveView
	CSRF, First, Next    string
	Live                 activityLive
	Rows                 []activityArchive
	CatalogueUnavailable bool
	Continued            bool
}

func readActivityOverview(ctx context.Context, app *App, after, authority string) (activityView, error) {
	return captureStable(ctx, app.Roots.catalogue, func(ctx context.Context, s *managementCapture) (activityView, error) {
		return captureActivityOverview(ctx, s, app, after, authority)
	})
}

func captureActivityOverview(ctx context.Context, s *managementCapture, app *App, after, authority string) (activityView, error) {
	v := activityView{First: "/activity", Continued: after != "", liveView: newLiveView(false), Live: app.activityLive(authority)}
	var ids []string
	e := s.read(ctx, func(q *sql.Conn) error {
		var e error
		ids, e = catalogueIDPage(ctx, q, after, false, activityPageSize+1)
		return e
	})
	if e != nil {
		return v, e
	}
	if len(ids) > activityPageSize {
		ids = ids[:activityPageSize]
		v.Next = "/activity?after=" + ids[len(ids)-1]
	}
	for _, id := range ids {
		mctx, closeMetadata := withMetadataScope(ctx)
		m, e := s.metadata(mctx, id)
		if e != nil {
			closeMetadata()
			return activityView{}, e
		}
		row := activityArchive{Meta: publicMeta(m), State: subscriptionState(m)}
		closeMetadata()
		if m.Invalid && !m.Deleting && !m.Paused {
			row.State = "held"
		}
		e = s.read(ctx, func(q *sql.Conn) error {
			cutoff := catalogueDeadline(v.Observed.Add(-app.Roots.catalogue.freshness()))
			until := v.Observed.UnixMilli()
			if e := q.QueryRowContext(ctx, `SELECT coalesce(sum(bucket='Pending'),0),coalesce(sum(bucket='Held'),0) FROM (SELECT `+integrityBucket()+` AS bucket`+integrityFrom+`)`, cutoff, until, id).Scan(&row.Pending, &row.Held); e != nil {
				return e
			}
			if e := q.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE a.state='pending' AND NOT `+missingNoteImageSQL("a")+`),count(*) FILTER(WHERE a.state='pending' AND a.retry_at>?1 AND a.kind!='`+noteImageKind+`')+(SELECT count(*) FROM companion_declarations d WHERE d.podcast_id=?2 AND d.current_id IS NOT NULL AND d.retry_at>?1 AND d.source_generation=p.source_generation AND d.generation=p.generation) FROM podcasts p LEFT JOIN companion_assets a ON a.podcast_id=p.podcast_id AND a.source_generation=p.source_generation WHERE p.podcast_id=?2`, v.Observed.UnixMilli(), id).Scan(&row.CompanionPending, &row.CompanionRetry); e != nil {
				return e
			}
			rows, e := q.QueryContext(ctx, `SELECT operation,retry_at,failures FROM upstream_retry WHERE podcast_id=? ORDER BY operation`, id)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r activityRetry
				var at int64
				if e = rows.Scan(&r.Operation, &at, &r.Failures); e != nil {
					return e
				}
				r.At = time.UnixMilli(at).UTC()
				row.Retries = append(row.Retries, r)
			}
			return rows.Err()
		})
		if e != nil {
			return activityView{}, e
		}
		row.LastPoll, row.Polled, row.Failed = app.Heartbeat.observation(id)
		if app.scheduler != nil {
			row.MediaOutcome = app.scheduler.mediaStatus(id)
		}
		v.Rows = append(v.Rows, row)
	}
	if e = s.check(ctx); e != nil {
		return activityView{}, e
	}
	return v, nil
}
func (app *App) handleActivity(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		http.Error(w, badRequestText, 400)
		return
	}
	for k, v := range q {
		if k != "after" || len(v) != 1 || !validRootBinding(v[0]) {
			http.Error(w, badRequestText, 400)
			return
		}
	}
	authority := browserRepairAuthority(csrfToken(r))
	v, e := readActivityOverview(r.Context(), app, q.Get("after"), authority)
	if e != nil {
		// The independently captured scheduler snapshot is still available
		// during catalogue contention. Never present partial catalogue counts.
		v = activityView{First: "/activity", Live: app.activityLive(authority), CatalogueUnavailable: true}
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "activity.html", v)
}
func (app *App) handleActivityLive(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	var b bytes.Buffer
	if e := app.Tmpl["activity.html"].ExecuteTemplate(&b, "activity-live", app.activityLive(browserRepairAuthority(csrfToken(r)))); e != nil {
		app.unavailablePage(w, r, "The activity could not be read.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}
