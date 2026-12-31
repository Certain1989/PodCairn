package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// One independent worker owns all outbound notification attempts, including
// explicit tests. It never waits on or performs network I/O inside catalogue
// or archive work admission. Each pass is bounded; no in-memory event queue.
type notificationWorker struct {
	app          *App
	ctx          context.Context
	done         chan struct{}
	mu           sync.Mutex
	cancel       context.CancelFunc
	cursor       string
	nextGlobal   time.Time
	nextScopes   time.Time
	nextAttempt  time.Time
	nextNotices  time.Time
	ready        atomic.Bool
	testRevision string
	testAt       sql.NullInt64
	testResult   string
	testPause    *receiverPause // that the receiver asked for, while it isn't saved yet
	testNext     time.Time
	unsettled    *sentMessage // sent, but the outcome isn't saved yet
	send         func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult
}

func newNotificationWorker(ctx context.Context, app *App) *notificationWorker {
	return &notificationWorker{app: app, ctx: ctx, done: make(chan struct{}), send: deliverNotification}
}
func (w *notificationWorker) interrupt() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		w.cancel()
	}
}
func (w *notificationWorker) run() { w.runWithStep(w.step) }

// Keep worker lifecycle and scheduling independent of the step implementation.
// A synthetic browser fixture can serialize its steps with local requests
// without changing catalogue admission or the production worker's behavior.
func (w *notificationWorker) runWithStep(step func(time.Time) error) {
	defer close(w.done)
	c := w.app.Roots.catalogue
	defer c.stopOnFault("notifications")
	// A previous process may have died after sending a test; never auto-replay it.
	for w.ctx.Err() == nil {
		if e := interruptNotificationTest(w.ctx, c); e == nil {
			break
		}
		select {
		case <-w.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	w.ready.Store(true)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var pause time.Time
	contain := func(now time.Time) (e error) {
		defer contained("notifications", errCatalogue, &e)
		checking("notifications")
		return step(now)
	}
	for {
		select {
		case <-w.ctx.Done():
			return
		case now := <-ticker.C:
			if now.Before(pause) {
				continue
			}
			e := contain(time.Now())
			if errors.Is(e, errCheckFault) {
				pause = now.Add(time.Minute) // don't fill the log with it
			}
			if e != nil && !errors.Is(e, errWriterBusy) && !errors.Is(e, context.Canceled) {
				slog.Warn("notifications could not be brought up to date", "reason", failureReason(e))
			}
		}
	}
}

// One scope read, plus a short write only if its projection changed. Source
// evidence is selected again in that transaction. No writes merely to poll.
func (w *notificationWorker) reconcile(now time.Time, scope string) error {
	return w.reconcileWith(now, scope, false)
}

func (w *notificationWorker) reconcileWith(now time.Time, scope string, summary bool) error {
	c := w.app.Roots.catalogue
	ctx := w.ctx
	verify := w.app.scheduler != nil && w.app.scheduler.verifyInterval > 0
	read := func(q catalogueQuery, apply notificationObserver) error {
		if scope == "" {
			// Reobserve capacity when reselecting committed source evidence.
			// A sample from before a newly recorded denial cannot clear it.
			storage, scheduler := w.globalObservations(now)
			if e := readGlobalNotificationEvidence(ctx, q, storage, scheduler, verify, apply); e != nil || !summary {
				return e
			}
			return readNoticeSummary(ctx, q, now, apply)
		}
		return readPodcastNotificationEvidence(ctx, q, scope, now, apply)
	}
	changed := false
	if e := c.read(ctx, func(q *sql.Conn) error {
		s, e := readNotificationSettings(ctx, q)
		if e != nil {
			return e
		}
		seen := c.sending.observed
		s.observed = &seen
		if scope != "" {
			if changed, e = pruneProblemRecords(ctx, q, nil, scope, now); e != nil {
				return e
			}
		}
		return read(q, func(scope, rule string, o notificationObservation) error {
			v, e := projectNotification(ctx, q, nil, s, scope, rule, o, now)
			changed = changed || v
			return e
		})
	}); e != nil || !changed {
		return e
	}
	return c.writeLook(ctx, func(tx *sql.Tx, s notificationSettings) error {
		if scope != "" {
			if _, e := pruneProblemRecords(ctx, tx, tx, scope, now); e != nil {
				return e
			}
		}
		return read(tx, func(scope, rule string, o notificationObservation) error {
			return observeNotification(ctx, tx, s, scope, rule, o, now)
		})
	})
}

// Read physical root evidence separately from catalogue authority. The
// projection retains failed reservation sizes across process restart.
type storageNotificationSnapshot struct {
	devices   []operationalDevice
	rootReady bool
	noBackup  bool // no scheduled backup can begin
}

func (w *notificationWorker) globalObservations(now time.Time) (storageNotificationSnapshot, notificationObservation) {
	r := w.app.Roots
	storage := storageNotificationSnapshot{operationalStorage(r), archiveRootBindingReady(r), w.app.backup.stuck(now)}
	scheduler := notificationUnknown
	switch w.app.activity.schedulerStatus(now, nil).State {
	case "stalled":
		scheduler = notificationImpaired(1, 1)
	case "busy", "idle", "paused":
		scheduler = notificationHealthy
	}
	return storage, scheduler
}
func (w *notificationWorker) step(now time.Time) error {
	// What cannot be brought up to date delays no other message.
	e := w.observe(now)
	if w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	return errors.Join(e, w.deliver(now))
}

func (w *notificationWorker) observe(now time.Time) (result error) {
	c := w.app.Roots.catalogue
	ctx := w.ctx
	// In-process timers ordinarily carry monotonic readings. Bound a
	// non-monotonic clock too, without extending an already clamped wait.
	w.nextGlobal = minTime(w.nextGlobal, now.Add(30*time.Second))
	w.nextScopes = minTime(w.nextScopes, now.Add(15*time.Second))
	w.nextAttempt = minTime(w.nextAttempt, now.Add(time.Second))
	if !now.Before(w.nextGlobal) {
		// The summary looks at every podcast, so it is considered less often.
		w.nextNotices = minTime(w.nextNotices, now.Add(5*time.Minute))
		summary := !now.Before(w.nextNotices)
		result = w.reconcileWith(now, "", summary)
		if summary {
			w.nextNotices = now.Add(5 * time.Minute)
		}
		w.nextGlobal = now.Add(30 * time.Second)
	}
	// At most eight scopes per turn. Rotate the keyset without scanning the
	// episode history; the pending delivery is rechecked just before admission.
	if !now.Before(w.nextScopes) {
		var ids []string
		if e := c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT podcast_id FROM podcasts WHERE podcast_id>? ORDER BY podcast_id LIMIT 8`, w.cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if e = rows.Scan(&id); e != nil {
					return e
				}
				ids = append(ids, id)
			}
			return rows.Err()
		}); e != nil {
			return errors.Join(result, e)
		}
		pause := 15 * time.Second
		for _, id := range ids {
			w.cursor = id
			e := w.reconcileOne(now, id)
			if errors.Is(e, errCheckFault) {
				pause, e = time.Minute, nil // it is in the log already
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if result == nil {
				result = e
			}
		}
		if len(ids) < 8 {
			w.cursor = ""
			w.nextScopes = now.Add(pause)
		}
	}
	return result
}

func (w *notificationWorker) reconcileOne(now time.Time, id string) (e error) {
	defer contained("the messages about a podcast", errCatalogue, &e)
	checking("podcast notifications")
	return w.reconcile(now, id)
}

func (w *notificationWorker) deliver(now time.Time) error {
	s, e := loadNotificationSchedule(w.ctx, w.app.Roots.catalogue, now)
	if e != nil {
		return e
	}
	if now.Before(w.nextAttempt) {
		return nil
	}
	if w.unsettled != nil {
		return w.settle() // it may ask for a pause, which s doesn't know; the answer to a test is newer
	}
	sent, e := w.deliverTest(s, now)
	if sent || w.ctx.Err() != nil {
		return errors.Join(e, w.ctx.Err())
	}
	return errors.Join(e, w.deliverIncident(s, now))
}

// deliverTest reports whether it used this turn. A test about which nothing can
// be found out yet waits for a minute, and the other messages go on.
func (w *notificationWorker) deliverTest(s notificationSettings, now time.Time) (bool, error) {
	if w.testPause != nil {
		return true, w.saveTestPause() // s doesn't know of it
	}
	if s.TestResult != "pending" || !s.TestAttempt.Valid || s.ReviewRequired {
		w.testRevision, w.testAt, w.testResult = "", sql.NullInt64{}, notificationUndecided
		return false, nil
	}
	at := catalogueTime(s.TestAttempt)
	if w.testRevision != s.Revision || w.testAt != s.TestAttempt {
		w.testRevision, w.testAt, w.testResult, w.testNext = s.Revision, s.TestAttempt, notificationUndecided, now
	}
	sent := false
	if w.testResult == notificationUndecided && s.paused(now) {
		w.testResult = s.Failure // asked for since the test was requested
	}
	if w.testResult == notificationUndecided {
		w.testNext = minTime(w.testNext, now.Add(time.Minute))
		if now.Before(w.testNext) {
			return false, nil
		}
		w.nextAttempt, w.testNext, sent = now.Add(time.Second), now.Add(time.Minute), true
		event := notificationEvent{ID: catalogueDigest([]byte(s.Revision + "\x00test\x00" + at.String()))[:32], Category: "test", Transition: "test", Severity: "info", OccurredAt: at}
		result := w.attempt(s, event, true)
		w.testResult, now = result.Status, time.Now()
		if result.Status == notificationUndecided {
			return true, nil
		}
		if result.Status == "rate-limited" {
			w.testPause = &receiverPause{s.Destination, now, now.Add(result.delay(1))}
			if e := w.saveTestPause(); e != nil {
				return true, e
			}
		}
	}
	return sent, finishNotificationTest(w.ctx, w.app.Roots.catalogue, s.Revision, at, w.testResult)
}

func (w *notificationWorker) saveTestPause() error {
	if e := pauseReceiver(w.ctx, w.app.Roots.catalogue, *w.testPause); e != nil {
		return e
	}
	w.testPause = nil
	return nil
}

func (w *notificationWorker) deliverIncident(s notificationSettings, now time.Time) error {
	c := w.app.Roots.catalogue
	ctx := w.ctx
	if !s.Enabled {
		return nil
	}
	var v notificationIncident
	var e error
	if e = c.read(ctx, func(q *sql.Conn) error { var e error; v, e = nextNotification(ctx, q, s, now); return e }); errors.Is(e, sql.ErrNoRows) {
		return nil
	} else if e != nil {
		return e
	}
	// Whatever cannot be read for this message delays this one alone.
	wait := func(e error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(e, finishNotification(ctx, c, v, notificationResult{Status: notificationUndecided}, time.Now()))
	}
	if e = w.reconcileWith(now, v.scope, v.rule == summaryRule); e != nil {
		return wait(e)
	}
	// Do not deliver a stale projection. A deletion, suppression or newer
	// revision invalidates this exact pending event before any outbound request.
	if e = c.read(ctx, func(q *sql.Conn) error {
		var e error
		v, e = scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule=? AND delivery_revision=? AND pending!='' AND state!='uncertain' AND due_at<=?`, v.scope, v.rule, s.Revision, now.UnixMilli()))
		return e
	}); errors.Is(e, sql.ErrNoRows) {
		return nil
	} else if e != nil {
		return e
	}
	event := v.event()
	if v.scope != "" {
		event.PodcastTitle = w.qualifiedTitle(s, v.scope)
		if v.rule == decisionRule {
			if e = c.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT coalesce(sum(1-login),0),coalesce(sum(login),0) FROM (`+waitingDecisionsSQL+`) WHERE podcast_id=?`, v.scope).Scan(&event.NewAudio, &event.Logins)
			}); e != nil {
				return wait(e)
			}
		}
	} else if v.rule == summaryRule {
		if event.Podcasts, event.PodcastCount, e = w.summaryDetails(ctx, s, now); e != nil {
			return wait(e)
		}
	}
	// Recheck source authority at each transport admission, including after
	// DNS and TLS. No catalogue lock spans network I/O. If the event ceased
	// to be actionable before transmission, leave it to the next projection.
	var superseded atomic.Bool
	guard := func(ctx context.Context, q catalogueQuery) error {
		current, e := scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule=?`, v.scope, v.rule))
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if errors.Is(e, sql.ErrNoRows) || current.occurrence != v.occurrence || current.revision != v.revision || current.pending != v.pending || current.state == "uncertain" {
			superseded.Store(true)
			return errOutboundPolicy
		}
		state, e := w.evidence(ctx, q, v)
		if e != nil {
			return e
		}
		wanted := "active"
		if v.pending == "recovery" {
			wanted = "healthy"
		}
		if state != wanted {
			superseded.Store(true)
			return errOutboundPolicy
		}
		return nil
	}
	w.nextAttempt = now.Add(time.Second)
	c.sending.begin(v, s.Destination)
	result := w.attempt(s, event, false, guard)
	if superseded.Load() {
		c.sending.end()
		return nil
	}
	w.unsettled = &sentMessage{v, result, time.Now()}
	return w.settle()
}

// sentMessage is an attempt whose outcome isn't saved yet.
type sentMessage struct {
	attempt notificationIncident
	result  notificationResult
	at      time.Time
}

// settle saves the outcome of the last attempt. Until that has worked, what is
// seen of its problem is still noted, and no other problem is told.
func (w *notificationWorker) settle() error {
	if w.unsettled == nil {
		return nil
	}
	c, v := w.app.Roots.catalogue, w.unsettled
	if e := finishNotification(w.ctx, c, v.attempt, v.result, v.at); e != nil {
		return e
	}
	w.unsettled = nil
	c.sending.end()
	return nil
}

// evidence is what is known about the problem of a message at this moment.
func (w *notificationWorker) evidence(ctx context.Context, q catalogueQuery, v notificationIncident) (state string, e error) {
	now := time.Now()
	apply := func(_, rule string, o notificationObservation) error {
		if rule == v.rule {
			state = o.state
		}
		return nil
	}
	if v.rule == summaryRule {
		e = readNoticeSummary(ctx, q, now, apply)
	} else if v.scope == "" {
		storage, scheduler := w.globalObservations(now)
		e = readGlobalNotificationEvidence(ctx, q, storage, scheduler, w.app.scheduler != nil && w.app.scheduler.verifyInterval > 0, apply)
	} else {
		e = readPodcastNotificationEvidence(ctx, q, v.scope, now, apply)
	}
	return state, e
}
func (w *notificationWorker) attempt(s notificationSettings, event notificationEvent, test bool, guards ...notificationGuard) notificationResult {
	ctx, cancel := context.WithCancel(w.ctx)
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
	defer func() { cancel(); w.mu.Lock(); w.cancel = nil; w.mu.Unlock() }()
	return w.send(ctx, s.Destination, event, notificationAdmissionFor(w.app.Roots.catalogue, s.Revision, test, guards...))
}

// qualifiedTitle reuses the complete established redaction classifier. A failed
// or restricted classification omits the optional title, never raw metadata.
func (w *notificationWorker) qualifiedTitle(s notificationSettings, podcast string) string {
	if !s.IncludeTitle {
		return ""
	}
	bounded, cancel := context.WithTimeout(w.ctx, time.Second)
	defer cancel()
	ctx, close := withMetadataScope(bounded)
	defer close()
	m, e := captureStable(ctx, w.app.Roots.catalogue, func(ctx context.Context, s *managementCapture) (PodcastMeta, error) {
		m, e := s.metadata(ctx, podcast)
		if e == nil {
			e = s.check(ctx)
		}
		return m, e
	})
	if e != nil || !m.descriptiveMetadata || m.MetadataContextRestricted || m.MetadataHistoryUnknown {
		return ""
	}
	title := publicTextContext(ctx, &m, m.Title, "")
	if strings.ContainsAny(title, "<>/\\@[]{}") || s.Destination.Token != "" && strings.Contains(title, s.Destination.Token) {
		return ""
	}
	return notificationTitle(title)
}
