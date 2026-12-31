package podcairn

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

const maxQueuedJobs = 200

var errQueueBusy = errors.New("management job queue busy")

type schedulerJob struct {
	id, kind, podcastID, locator, episode string
	generation, sourceGeneration          uint64
	deleteOwned                           int
	deleteCompanionFiles                  int
	deleteRetire                          bool
	strictMetadata, plainHTTP             bool
	audioFormat, folder                   string
	login                                 *feedLogin
	placed                                bool // has a reserved place in the queue
	full                                  bool // read the whole feed, even if it has not changed
	verifyCtx                             context.Context
	repair                                repairJobSpec
	verify                                *verificationRun
	notBefore                             time.Time
}

// A manual verification covers the whole podcast in bounded steps, so that
// other scheduler work continues in between.
type verificationRun struct {
	passed  passedOver
	started time.Time
	total   int
	report  verificationReport
}

func (p *verificationRun) summary() string {
	return fmt.Sprintf("%d of %d files checked. %s", p.report.checked(), p.total, p.report.summary())
}

func (j schedulerJob) key() string {
	if j.isRepair() {
		return j.repairKey()
	}
	if j.kind == "requalify" {
		return fmt.Sprintf("requalify:%s:%s:%d:%d", j.podcastID, j.episode, j.generation, j.sourceGeneration)
	}
	if j.kind == "verify" {
		return "verify:" + j.podcastID + ":" + j.episode
	}
	if j.kind == "delete" {
		return fmt.Sprintf("delete:%s:%d:%d:%d:%t", j.podcastID, j.generation, j.deleteOwned, j.deleteCompanionFiles, j.deleteRetire)
	}
	if j.kind == "add" {
		login := ""
		if j.login != nil {
			login = fmt.Sprintf("%x", sha256.Sum256([]byte(j.login.evidence())))
		}
		return fmt.Sprintf("add:%t:%t:%s:%s:%s:%s", j.strictMetadata, j.plainHTTP, j.audioFormat, login, j.folder, j.locator)
	}
	return fmt.Sprintf("refresh:%s:%d:%d:%t", j.podcastID, j.generation, j.sourceGeneration, j.full)
}

func (j schedulerJob) options() subscriptionOptions {
	return subscriptionOptions{strict: j.strictMetadata, plainHTTP: j.plainHTTP, audioFormat: j.audioFormat, login: j.login, folder: j.folder}
}

type jobNavigation struct{ back, kind, deletionID, verificationSummary string }

type archiveScheduler struct {
	retryClock                              func() time.Time // optional deterministic scheduler clock
	app                                     *App
	ctx                                     context.Context
	nativeRunning                           atomic.Bool
	mu                                      sync.Mutex
	queue                                   []schedulerJob
	keys                                    map[string]string
	status                                  map[string]string
	navigation                              map[string]jobNavigation
	completed                               []string
	repairViews                             map[string]repairJobView
	runningRepairID                         string
	runningRepairCancel                     context.CancelFunc
	active                                  map[string]context.CancelFunc
	wake                                    chan struct{}
	verifyInterval, pollInterval            time.Duration
	freshnessMeasured                       time.Time     // by the coordinator, or before it starts
	pollEvery                               time.Duration // coordinator-owned time between passes
	pollReview                              atomic.Bool   // a podcast's interval changed
	polled                                  map[string]polledFeed
	verifyPassBudget                        verificationPassBudget
	verificationRetryAfter                  time.Time
	verificationInitialized                 bool
	rssHints                                verificationHintQueue
	rssHintsEnabled                         bool
	hintOpportunities, hintQuantumCount     int
	hintBytesQuantum                        int64
	hintDurationQuantum                     time.Duration
	hintWindow                              verificationHintWindow
	catchUp                                 verificationCatchUp // coordinator-owned
	promotions                              promotionSweep      // coordinator-owned
	runningVerifyID, runningVerifyPodcastID string
	runningVerifyCancel                     context.CancelFunc
	retryMu                                 sync.Mutex // protects retry fallback across coordinator and acquisition worker
	retries, mediaRetries                   map[string]retryState
	serverRetries                           map[string]retryState
	coverRetries                            map[string]retryState
	// Owned exclusively by the scheduler goroutine; bounded by subscriptions.
	mediaReady                                       map[string]bool
	reserved                                         int // places in the queue
	mediaAfter                                       map[string]uint32
	mediaRest                                        map[string]time.Time // see restAfter
	nativePollAfter, nativeMediaAfter                string
	deletionCursor, deletionRecoveryCursor           string
	deletionResults                                  chan deletionWorkResult // coordinator-owned; one worker, joined on shutdown
	deletionActive                                   bool
	deletionDue, deletionHeldDue, deletionPreferHeld bool
	journalRecoveryCursor                            string
	artworkRecoveryCursor                            string
	companionRecoveryCursor                          string
	companionRepairCursor                            string
	mediaDue                                         bool
	mediaResults                                     chan mediaWorkResult
	mediaActive                                      string      // coordinator-owned active acquisition podcast ID
	mediaWorking                                     atomic.Bool // a download or check is running
	mediaPromotes                                    string      // podcast of the original that the active promotion examines
	pollRecoveryDue                                  bool
	// Management readers see only fixed diagnostic categories.
	mediaState map[string]string
	removed    []string // successful HTTP empty-subscription removals; drained by coordinator
}

type retryState struct {
	failures int
	next     time.Time
}

func newScheduler(ctx context.Context, app *App) *archiveScheduler {
	return &archiveScheduler{app: app, ctx: context.WithValue(ctx, schedulerCatalogueContext{}, true), keys: make(map[string]string), status: make(map[string]string), navigation: make(map[string]jobNavigation), repairViews: make(map[string]repairJobView), active: make(map[string]context.CancelFunc), wake: make(chan struct{}, 1), retries: make(map[string]retryState), serverRetries: make(map[string]retryState), mediaRetries: make(map[string]retryState), mediaReady: make(map[string]bool), mediaAfter: make(map[string]uint32), mediaRest: make(map[string]time.Time), coverRetries: make(map[string]retryState), mediaState: make(map[string]string), polled: make(map[string]polledFeed), promotions: promotionSweep{started: time.Now().UnixMilli(), before: time.Now().UnixMilli()}}
}

// Only the already-admitted native coordinator and its two bounded worker
// slots may queue for short catalogue transactions. The service never holds
// the catalogue mutex across a transport or media operation. Synchronous
// callers retain the ordinary scheduler admission policy; HTTP keeps its
// immediate admission. Cancellation reaches all admitted turns.
func (s *archiveScheduler) turnContext() context.Context {
	if s.nativeRunning.Load() {
		return context.WithValue(s.ctx, catalogueQueuedContext{}, true)
	}
	return s.ctx
}

func (s *archiveScheduler) effectiveVerificationBudget() verificationPassBudget {
	if s.verifyPassBudget.bytes <= 0 {
		return defaultVerificationPassBudget()
	}
	return s.verifyPassBudget
}

func verificationHintQuantumLimits(budget verificationPassBudget) (int, int64, time.Duration) {
	// Round down: a minimum-sized ordinary budget must never be replaced by
	// a hint. The ordinary pass can use any capacity not consumed by hints.
	return min(8, budget.objects/4), min(verificationHintByteCap, budget.bytes/4), budget.duration / 4
}

// Admit an entire bounded batch or none. Coalesce matching queued/active
// refreshes and adds. Completed job IDs are bounded, process-local status only.
// reserve keeps a place in the queue for one job of a request that has to change
// something first. That job is marked as placed, and release follows once it is queued or not.
func (s *archiveScheduler) reserve() (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || len(s.queue)+s.reserved >= s.app.budgets.effective().QueueJobs {
		return nil, false
	}
	s.reserved++
	return func() { s.mu.Lock(); defer s.mu.Unlock(); s.reserved-- }, true
}

func (s *archiveScheduler) enqueue(jobs []schedulerJob) ([]string, error) {
	if len(jobs) == 0 || len(jobs) > s.app.budgets.effective().QueueJobs || s.ctx.Err() != nil {
		return nil, errQueueBusy
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	newKeys := map[string]string{}
	repairCount := 0
	for id := range s.repairViews {
		if s.status[id] == "queued" || s.status[id] == "running" {
			repairCount++
		}
	}
	var fresh []schedulerJob
	var ids []string
	for _, job := range jobs {
		key := job.key()
		if id, ok := s.keys[key]; ok {
			ids = append(ids, id)
			continue
		}
		if id, ok := newKeys[key]; ok {
			ids = append(ids, id)
			continue
		}
		if job.isRepair() {
			if repairCount >= 2 {
				return nil, errQueueBusy
			}
			repairCount++
		}
		if !job.placed && len(s.queue)+s.reserved+len(fresh) >= s.app.budgets.effective().QueueJobs {
			return nil, errQueueBusy
		}
		id, err := randomName("")
		if err != nil {
			return nil, errQueueBusy
		}
		job.id = id
		newKeys[key] = id
		ids = append(ids, id)
		fresh = append(fresh, job)
	}
	for _, job := range fresh {
		s.queue = append(s.queue, job)
		s.keys[job.key()] = job.id
		s.status[job.id] = "queued"
		info := jobNavigation{back: "/", kind: "Adding a podcast"}
		if job.kind == "refresh" || job.kind == "verify" || job.kind == "requalify" {
			info.back = "/podcasts/" + publicID(job.podcastID)
			info.kind = "Looking for new episodes"
			if job.kind == "requalify" {
				info.kind = "Trying an episode again"
			}
			if job.kind == "verify" {
				info.kind = verificationJob
			}
			if job.full {
				info.back += "/leaving"
			}
		}
		if job.kind == "delete" {
			info = jobNavigation{back: "/", kind: "Deleting the podcast", deletionID: job.podcastID}
		}
		s.navigation[job.id] = info
		if job.isRepair() {
			s.repairViews[job.id] = repairJobView{spec: job.repair, podcast: job.podcastID, episode: job.episode, operation: job.kind}
		}
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return ids, nil
}

// mediaUses reports whether the media lane works on this podcast.
func (s *archiveScheduler) mediaUses(id string) bool {
	return s.mediaActive != "" && id != "" && (id == s.mediaActive || id == s.mediaPromotes)
}

func (s *archiveScheduler) pop() (schedulerJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return schedulerJob{}, false
	}
	// Work targeting the active acquisition or deletion slot must wait,
	// without preventing unrelated management jobs from progressing.
	index := 0
	now := time.Now()
	for index < len(s.queue) && (now.Before(s.queue[index].notBefore) || (s.deletionActive && s.queue[index].kind == "delete") || s.mediaUses(s.queue[index].podcastID)) {
		index++
	}
	if index == len(s.queue) {
		return schedulerJob{}, false
	}
	job := s.queue[index]
	copy(s.queue[index:], s.queue[index+1:])
	s.queue[len(s.queue)-1] = schedulerJob{}
	s.queue = s.queue[:len(s.queue)-1]
	s.status[job.id] = "running"
	if job.isRepair() {
		job.verifyCtx, s.runningRepairCancel = context.WithCancel(s.turnContext())
		s.runningRepairID = job.id
	} else if job.kind == "verify" {
		job.verifyCtx, s.runningVerifyCancel = context.WithCancel(s.turnContext())
		s.runningVerifyID, s.runningVerifyPodcastID = job.id, job.podcastID
	}
	return job, true
}
func (s *archiveScheduler) finish(job schedulerJob, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishLocked(job, state)
}
func (s *archiveScheduler) finishLocked(job schedulerJob, state string) {
	if job.id == s.runningRepairID && s.runningRepairCancel != nil {
		s.runningRepairCancel()
		s.runningRepairCancel = nil
		s.runningRepairID = ""
	}
	if job.id == s.runningVerifyID && s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
		s.runningVerifyCancel = nil
		s.runningVerifyID = ""
		s.runningVerifyPodcastID = ""
	}
	delete(s.keys, job.key())
	s.status[job.id] = state
	s.completed = append(s.completed, job.id)
	if len(s.completed) > s.app.budgets.effective().QueueJobs {
		delete(s.status, s.completed[0])
		delete(s.navigation, s.completed[0])
		delete(s.repairViews, s.completed[0])
		s.completed = s.completed[1:]
	}
}
func (s *archiveScheduler) jobStatus(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status[id]
}
func (s *archiveScheduler) jobInfo(id string) jobNavigation {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.navigation[id]
	if info.back == "" {
		info.back = "/"
	}
	return info
}
func (s *archiveScheduler) cancelPodcast(podcastID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runningVerifyPodcastID == podcastID && s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
	}
	if cancel := s.active[podcastID]; cancel != nil {
		cancel()
	}
}
func (s *archiveScheduler) begin(slug string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(s.turnContext())
	s.mu.Lock()
	s.active[slug] = cancel
	s.mu.Unlock()
	ctx, closeMetadata := withMetadataScope(ctx)
	return ctx, func() { cancel(); closeMetadata(); s.mu.Lock(); delete(s.active, slug); s.mu.Unlock() }
}

func validNewLocator(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && validateAcquisitionLocator(httpsLocator(u)) == nil
}

func validPublicLocator(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && validateLocator(httpsLocator(u)) == nil
}

func (s *archiveScheduler) runJob(job schedulerJob) {
	// Only the bound catalogue is a supported archive authority. Fail closed
	// if a management job is invoked without it; never create a second archive.
	if s.app.Roots == nil {
		s.finish(job, "failed")
		return
	}
	if job.isRepair() {
		s.runRepairJob(job)
		return
	}
	budget := newAcquisitionPassBudget(s.app.budgets)
	success := false
	var readyPodcastID string
	switch job.kind {
	case "delete":
		s.dispatchDeletion(job.podcastID, &job, false)
		return
	case "verify":
		ctx := job.verifyCtx
		if ctx == nil {
			ctx = s.turnContext()
		}
		s.runVerify(ctx, job)
		return
	case "requalify":
		ctx, cancel := context.WithTimeout(s.turnContext(), 5*time.Minute)
		defer cancel()
		if s.retryBlocked(job.podcastID, "feed", s.retryNow()) {
			s.finish(job, jobDeferred)
			return
		}
		ctx, activity := s.app.activity.begin(ctx, "Trying an episode again", job.podcastID, job.episode)
		e := requalifyEpisode(ctx, s.app.Roots, podcastClient(ctx, s.app.Roots.catalogue, s.app.Client, budget, job.podcastID), job)
		activity.finish(activityOutcome(e, "Episode tried again"))
		if errors.Is(e, errUpstreamDeferred) {
			s.finish(job, jobDeferred)
			return
		}
		success = e == nil
		if success {
			readyPodcastID = job.podcastID
		}
	case "refresh":
		started := time.Now()
		success = s.refreshArchive(job.podcastID, budget, &job)
		if success {
			s.polled[job.podcastID] = polledFeed{started, job.generation, job.sourceGeneration}
			readyPodcastID = job.podcastID
		}
	case "add":
		var err error
		ctx, activity := s.app.activity.begin(s.turnContext(), "Reading the feed of a new podcast", "", "")
		readyPodcastID, err = createCatalogueSubscriptionWithOptions(ctx, s.app.Roots, scopedClient(ctx, s.app.Client, budget), job.locator, job.options())
		if validRootBinding(readyPodcastID) {
			activity.update(func(v *acquisitionObservation) { v.Archive = publicID(readyPodcastID) })
		}
		activity.finish(activityOutcome(err, "Subscribed; the episodes are downloaded next"))
		success = err == nil
	}
	state := "failed"
	if success {
		state = "complete"
	} else if s.ctx.Err() != nil {
		state = "cancelled"
	}
	if success && job.kind == "add" && readyPodcastID != "" {
		s.mu.Lock()
		s.navigation[job.id] = jobNavigation{back: "/podcasts/" + publicID(readyPodcastID), kind: "Adding a podcast"}
		s.mu.Unlock()
	}
	s.finish(job, state)
	if success && job.kind == "refresh" {
		s.retryRemainingHeld(job.podcastID)
	}
	if success && readyPodcastID != "" {
		s.mediaReady[readyPodcastID] = true
		s.mediaDue = true
	}
}

func (s *archiveScheduler) runVerify(ctx context.Context, job schedulerJob) {
	var e error
	if job.verify == nil {
		job.verify = &verificationRun{started: time.Now()}
	}
	p := job.verify
	if e == nil {
		var step verificationReport
		passed := len(p.passed.ids)
		step, e = verifyPodcastStep(ctx, s.app.Roots, job.podcastID, job.episode, p.started, &p.passed)
		bytes := p.report.Bytes + step.Bytes
		if e == nil && step.Status == "partial" && step.checked() == 0 && len(p.passed.ids) == passed {
			e = errVerificationDeferred // nothing left that fits a step
		}
		// A cancelled step still tells what was observed until then.
		report, total, re := observedSince(context.WithoutCancel(ctx), s.app.Roots.catalogue, job.podcastID, job.episode, p.started)
		if re == nil {
			p.report, p.total = report, total
			for status, n := range p.passed.held.AudioOutcomes {
				p.report.record("audio", status, n)
			}
			for status, n := range p.passed.held.CompanionOutcomes {
				p.report.record("companion", status, n)
			}
			if status := p.passed.held.CoverStatus; status != "" {
				p.report.record("cover", status, 1)
			}
		} else if e == nil {
			e = re
		}
		p.report.Bytes, p.report.Status, p.report.Coverage = bytes, step.Status, step.Coverage
	}
	busy := errors.Is(e, errWriterBusy) && ctx.Err() == nil
	more := e == nil && p.report.Status == "partial"
	state := "failed"
	switch {
	case more || busy:
		p.report.Coverage = "in progress"
	case e == nil:
		p.report.settle(job.episode)
		state = p.report.Status
	case errors.Is(e, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		state = "cancelled"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.navigation[job.id]
	info.verificationSummary = p.summary()
	s.navigation[job.id] = info
	if !more && !busy {
		s.finishLocked(job, state)
		log := slog.Info
		if state != "complete" && state != "verified" {
			log = slog.Warn
		}
		log("verification ended", "podcast", publicID(job.podcastID), "result", state, "checked", p.report.checked(), "of", p.total)
		return
	}
	if s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
	}
	s.runningVerifyCancel, s.runningVerifyID, s.runningVerifyPodcastID = nil, "", ""
	job.verifyCtx = nil
	if busy {
		job.notBefore = time.Now().Add(time.Second)
		time.AfterFunc(time.Second, s.signal)
	}
	s.queue = append(s.queue, job)
	s.signal()
}

func (s *archiveScheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *archiveScheduler) run(interval time.Duration) {
	s.runNative(interval, time.Minute)
}

// Native work uses one coordinator for polling and management and one
// bounded acquisition slot. One scoped deletion worker can carry approved
// work between turns; results and scheduling state remain coordinator-owned. Each cycle services
// at most one queued job, one feed request,
// one due recovery pass and one ready podcast. Overdue ticks coalesce; they
// never displace other classes or restart a partly completed bounded pass.
func (s *archiveScheduler) runNative(interval, continuationInterval time.Duration) {
	s.nativeRunning.Store(true)
	defer s.nativeRunning.Store(false)
	s.pollInterval = interval
	s.app.activity.markCoordinator("busy", time.Now(), schedulerBusyWindow, s.verifyInterval != 0)
	defer s.app.activity.markCoordinatorStopped()
	s.deletionResults = make(chan deletionWorkResult, 1)
	s.mediaResults = make(chan mediaWorkResult, 1)
	defer func() {
		if s.mediaActive != "" {
			<-s.mediaResults
			s.mediaActive = ""
		}
		s.mediaResults = nil
	}()
	defer func() {
		// The service owns archive roots until this coordinator returns.
		// Cancellation reaches the worker; wait before allowing root close.
		if s.deletionActive {
			s.applyDeletionResult(<-s.deletionResults)
			s.deletionActive = false
		}
		s.deletionResults = nil
	}()
	s.deletionPass()
	s.pollEvery = s.pollTick(interval)
	pollTicker := time.NewTicker(s.pollEvery)
	s.app.activity.tick(time.Now().Add(s.pollEvery))
	defer pollTicker.Stop()
	continuationTicker := time.NewTicker(continuationInterval)
	defer continuationTicker.Stop()
	pollDue, continuationDue := true, false
	var companionScan bool
	var companionAfter string
	var companionNow time.Time
	var poll *nativePollPass
	var media *nativeMediaPass
	// A completed poll offers its remaining budget to acquisition. Coalesce
	// with a pending continuation; never reset an in-progress media budget.
	var pendingBudget *passBudget
	var verificationPrefer bool
	invalidateMedia := func(id string) {
		if media != nil && id != "" {
			delete(media.inventoried, id)
			delete(media.coverDone, id)
			delete(media.blocked, id)
		}
	}
	collectMedia := func() {
		if s.mediaActive != "" {
			select {
			case v := <-s.mediaResults:
				s.mediaActive, s.mediaPromotes = "", ""
				s.applyMediaResult(media, v)
			default:
			}
		}
		if s.pollRecoveryDue && s.mediaActive == "" {
			s.recoverPollInventory()
		}
	}

	for s.ctx.Err() == nil {
		s.app.activity.markCoordinator("busy", time.Now(), schedulerBusyWindow, s.verifyInterval != 0)
		if s.deletionActive {
			select {
			case result := <-s.deletionResults:
				s.deletionActive = false
				s.applyDeletionResult(result)
			default:
			}
		}
		collectMedia()
		s.drainNativeRemovals()
		// Coalesce a due pass while the deletion worker is occupied; alternate
		// ordinary and held work when both are due. Do not lose an overdue tick.
		servicedDeletion := false
		if !s.deletionActive && (s.deletionDue || s.deletionHeldDue) {
			if s.deletionHeldDue && (!s.deletionDue || s.deletionPreferHeld) {
				s.retryHeldDeletion(s.turnContext())
				s.deletionPreferHeld = false
			} else {
				s.deletionPass()
				s.deletionPreferHeld = true
			}
			servicedDeletion = true
		}
		if s.pollReview.Swap(false) {
			// The pass itself adopts the new tick and skips feeds not yet due.
			pollDue = true
		}
		select {
		case tick := <-pollTicker.C:
			s.app.activity.tick(tick.Add(s.pollEvery))
			pollDue = true
		default:
		}
		select {
		case <-continuationTicker.C:
			continuationDue = true
			if s.rssHintsEnabled && s.rssHints.len() != 0 {
				s.hintOpportunities = max(s.hintOpportunities, 4)
			}
		default:
		}
		// Service one management job before advancing the bounded poll cursor.
		worked := servicedDeletion
		if job, ok := s.pop(); ok {
			s.runJob(job)
			invalidateMedia(job.podcastID)
			worked = true
		}
		if s.ctx.Err() != nil {
			return
		}
		// Start a coalesced poll only when no previous pass is active.
		if poll == nil && pollDue {
			pollDue = false
			// Removed, retired and resubscribed podcasts also change the tick.
			if every := s.pollTick(interval); every != s.pollEvery {
				s.pollEvery = every
				pollTicker.Reset(every)
				s.app.activity.tick(time.Now().Add(every))
			}
			s.app.activity.pass(true)
			started := time.Now()
			ctx, cancel := context.WithTimeout(s.turnContext(), min(max(interval, time.Second), verificationTimeout))
			if e := expireRepairPreviews(ctx, s.app.Roots, started); e != nil {
				slog.Warn("expired repair previews could not be removed", "reason", failureReason(e))
			}
			cancel()
			if !s.app.Roots.catalogue.recoveryRequired() {
				poll = s.startPoll()
				if poll != nil {
					poll.started = started
				}
			}
			if poll == nil {
				s.app.activity.pass(false)
			}
			worked = true
		}
		if poll != nil {
			before := poll.attempted
			done := s.stepPoll(poll)
			if poll.attempted != before {
				invalidateMedia(poll.last)
			}
			if done {
				s.app.activity.pass(false)
				pendingBudget = poll.budget
				s.mediaDue = true
				poll = nil
			}
			worked = true
		}
		if s.ctx.Err() != nil {
			return
		}
		// Observe a continuation tick that arrived during a slow feed/job.
		select {
		case <-continuationTicker.C:
			continuationDue = true
		default:
		}
		if continuationDue {
			continuationDue = false
			s.deletionPass()
			if !companionScan {
				companionScan = true
				companionAfter = ""
				companionNow = time.Now()
			}
			if len(s.mediaReady) != 0 {
				s.mediaDue = true
			}
			worked = true
		}
		// Discover companion readiness in bounded pages without resetting media.
		if companionScan {
			ids, next, err := dueCompanionPodcastPage(s.turnContext(), s.app.Roots.catalogue, companionNow, companionAfter)
			if err != nil {
				companionScan = false
			} else {
				for _, id := range ids {
					s.mediaReady[id] = true
				}
				if len(ids) != 0 {
					s.mediaDue = true
				}
				companionAfter, companionScan = next, next != ""
			}
			worked = true
		}
		// A worker may have finished while an unrelated feed/job was in
		// flight. Consume its result now rather than delay the next acquisition
		// turn until after another possibly slow poll.
		collectMedia()
		s.drainNativeRemovals()
		// Transfer the pending budget only when starting a new media pass.
		if media == nil && s.mediaDue {
			s.mediaDue = false
			if pendingBudget == nil {
				pendingBudget = newAcquisitionPassBudget(s.app.budgets)
			}
			media = s.startMedia(pendingBudget)
			pendingBudget = nil
			worked = true
		}
		if s.mediaActive == "" && s.tryDispatchRSSHint(media, time.Now()) {
			worked = true
		}
		verifies := s.mediaActive == "" && s.verifyInterval != 0 && !s.app.Roots.catalogue.recoveryRequired()
		var due bool
		if verifies {
			var dueErr error
			due, dueErr = scheduledVerificationDue(s.turnContext(), s.app.Roots.catalogue, s.verifyInterval, time.Now())
			if dueErr != nil {
				slog.Warn("the state of the scheduled verification could not be read", "reason", failureReason(dueErr))
			}
			due = due && !time.Now().Before(s.verificationRetryAfter)
		}
		waiting := media != nil || due || verifies && s.catchUp.ready(time.Now())
		if s.mediaActive == "" && !s.app.Roots.catalogue.recoveryRequired() && s.promotions.due(waiting, time.Now()) {
			if v, ok := s.promotions.next(s.turnContext(), s.app.Roots.catalogue, time.Now()); ok {
				s.dispatchMedia(media, mediaWork{promotion: &v})
				worked = true
			}
		}
		// Arbitrate every available media-lane boundary, including cycles
		// that also serviced poll or management work. Those cycles must not
		// indefinitely postpone a due scheduled verification turn.
		if verifies && s.mediaActive == "" {
			if due && (media == nil || verificationPrefer) {
				s.dispatchMedia(media, mediaWork{verification: true})
				verificationPrefer = false
				worked = true
			} else if media != nil {
				if s.stepMedia(media) {
					media = nil
				}
				verificationPrefer = due
				worked = true
			} else if s.catchUp.ready(time.Now()) {
				s.dispatchMedia(nil, mediaWork{catchUp: &s.catchUp.next})
				worked = true
			}
		} else if media != nil && s.mediaActive == "" {
			if s.stepMedia(media) {
				media = nil
			}
			worked = true
		}
		if worked {
			continue
		}
		state := "idle"
		if s.deletionActive || s.mediaActive != "" {
			state = "busy"
		}
		s.app.activity.markCoordinator(state, time.Now(), min(interval, continuationInterval)+30*time.Second, s.verifyInterval != 0)
		// Nothing else wakes the coordinator for the next try of the sweep.
		var sweep <-chan time.Time
		if s.mediaActive == "" {
			sweep = time.After(max(100*time.Millisecond, time.Until(s.promotions.wakeAt())))
		}
		select {
		case <-s.ctx.Done():
			return
		case <-sweep:
		case tick := <-pollTicker.C:
			s.app.activity.tick(tick.Add(s.pollEvery))
			pollDue = true
		case <-continuationTicker.C:
			continuationDue = true
			if s.rssHintsEnabled && s.rssHints.len() != 0 {
				s.hintOpportunities = max(s.hintOpportunities, 4)
			}
		case <-s.wake:
		}
	}
}

// Cancellation applies only to verification jobs, never acquisition/repair.
func (s *archiveScheduler) cancelVerify(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == s.runningVerifyID && s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
		return true
	}
	for i, job := range s.queue {
		if job.id != id || job.kind != "verify" {
			continue
		}
		copy(s.queue[i:], s.queue[i+1:])
		s.queue[len(s.queue)-1] = schedulerJob{}
		s.queue = s.queue[:len(s.queue)-1]
		s.finishLocked(job, "cancelled")
		return true
	}
	return false
}

// Never cancel an approved or confirmation job. A cancelled preparation may
// leave partial private evidence held for restart, not publication authority.
func (s *archiveScheduler) cancelRepairJob(id, authority string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.repairViews[id]
	if !ok || v.spec.authority != authority || (v.operation != "repair-plan" && v.operation != "repair-preview") {
		return false
	}
	if id == s.runningRepairID && s.runningRepairCancel != nil {
		s.runningRepairCancel()
		return true
	}
	for i, job := range s.queue {
		if job.id == id && job.isRepair() {
			copy(s.queue[i:], s.queue[i+1:])
			s.queue[len(s.queue)-1] = schedulerJob{}
			s.queue = s.queue[:len(s.queue)-1]
			s.finishLocked(job, "cancelled")
			return true
		}
	}
	return false
}
