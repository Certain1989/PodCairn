package podcairn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"
)

const maxQueuedJobs = 200

var errQueueBusy = errors.New("management job queue busy")

type legacyJob struct {
	id, kind, slug, locator, episode string
	generation, sourceGeneration     uint64
	deleteOwned                      int
	deleteCompanionFiles             int
	deleteRetire                     bool
	strictMetadata                   bool
	verifyCtx                        context.Context
	repair                           repairJobSpec
}

func (j legacyJob) key() string {
	if j.isRepair() {
		return j.repairKey()
	}
	if j.kind == "requalify" {
		return fmt.Sprintf("requalify:%s:%s:%d:%d", j.slug, j.episode, j.generation, j.sourceGeneration)
	}
	if j.kind == "verify" {
		return "verify:" + j.slug + ":" + j.episode
	}
	if j.kind == "delete" {
		return fmt.Sprintf("delete:%s:%d:%d:%d:%t", j.slug, j.generation, j.deleteOwned, j.deleteCompanionFiles, j.deleteRetire)
	}
	if j.kind == "add" {
		return fmt.Sprintf("add:%t:%s", j.strictMetadata, j.locator)
	}
	return fmt.Sprintf("refresh:%s:%d:%d", j.slug, j.generation, j.sourceGeneration)
}

type jobNavigation struct{ back, kind, deletionID, verificationSummary string }

type legacyScheduler struct {
	retryClock                         func() time.Time // optional deterministic scheduler clock
	app                                *App
	ctx                                context.Context
	mu                                 sync.Mutex
	queue                              []legacyJob
	keys                               map[string]string
	status                             map[string]string
	navigation                         map[string]jobNavigation
	completed                          []string
	repairViews                        map[string]repairJobView
	runningRepairID                    string
	runningRepairCancel                context.CancelFunc
	active                             map[string]context.CancelFunc
	wake                               chan struct{}
	cursor                             int
	verifyInterval, pollInterval       time.Duration
	runningVerifyID, runningVerifySlug string
	runningVerifyCancel                context.CancelFunc
	retries, mediaRetries              map[string]retryState
	serverRetries                      map[string]retryState
	// Owned exclusively by the scheduler goroutine; bounded by subscriptions.
	mediaReady                                       map[string]bool
	mediaAfter                                       map[string]uint32
	coverRetries                                     map[string]retryState
	nativePollAfter, nativeMediaAfter                string
	deletionCursor, deletionRecoveryCursor           string
	deletionResults                                  chan deletionWorkResult // coordinator-owned; one worker, joined on shutdown
	deletionActive                                   bool
	deletionDue, deletionHeldDue, deletionPreferHeld bool
	journalRecoveryCursor                            string
	artworkRecoveryCursor                            string
	companionRecoveryCursor                          string
	companionRepairCursor                            string
	promotionCursor                                  string
	mediaDue                                         bool
	// Management readers see only fixed diagnostic categories.
	mediaState map[string]string
	removed    []string // successful HTTP empty-subscription removals; drained by coordinator
}

type retryState struct {
	failures int
	next     time.Time
}

func newScheduler(ctx context.Context, app *App) *legacyScheduler {
	return &legacyScheduler{app: app, ctx: context.WithValue(ctx, schedulerCatalogueContext{}, true), keys: make(map[string]string), status: make(map[string]string), navigation: make(map[string]jobNavigation), repairViews: make(map[string]repairJobView), active: make(map[string]context.CancelFunc), wake: make(chan struct{}, 1), retries: make(map[string]retryState), serverRetries: make(map[string]retryState), mediaRetries: make(map[string]retryState), mediaReady: make(map[string]bool), mediaAfter: make(map[string]uint32), coverRetries: make(map[string]retryState), mediaState: make(map[string]string)}
}

// Admit an entire bounded batch or none. Coalesce matching queued/active
// refreshes and adds. Completed job IDs are bounded, process-local status only.
func (s *legacyScheduler) enqueue(jobs []legacyJob) ([]string, error) {
	if len(jobs) == 0 || len(jobs) > maxQueuedJobs || s.ctx.Err() != nil {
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
	var fresh []legacyJob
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
		if len(s.queue)+len(fresh) >= maxQueuedJobs {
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
		info := jobNavigation{back: "/", kind: "Subscription"}
		if job.kind == "refresh" || job.kind == "verify" || job.kind == "requalify" {
			info.back = "/podcasts/" + publicID(job.slug)
			info.kind = "Feed refresh"
			if job.kind == "requalify" {
				info.kind = "Episode requalification"
			}
			if job.kind == "verify" {
				info.kind = "Verification"
			}
		}
		if job.kind == "delete" {
			info = jobNavigation{back: "/", kind: "Confirmed deletion", deletionID: job.slug}
		}
		s.navigation[job.id] = info
		if job.isRepair() {
			s.repairViews[job.id] = repairJobView{spec: job.repair, podcast: job.slug, episode: job.episode, operation: job.kind}
		}
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return ids, nil
}
func (s *legacyScheduler) pop() (legacyJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return legacyJob{}, false
	}
	// A queued deletion must wait for the single scoped worker, not
	// prevent unrelated management jobs from progressing.
	index := 0
	for index < len(s.queue) && s.deletionActive && s.queue[index].kind == "delete" {
		index++
	}
	if index == len(s.queue) {
		return legacyJob{}, false
	}
	job := s.queue[index]
	copy(s.queue[index:], s.queue[index+1:])
	s.queue[len(s.queue)-1] = legacyJob{}
	s.queue = s.queue[:len(s.queue)-1]
	s.status[job.id] = "running"
	if job.isRepair() {
		job.verifyCtx, s.runningRepairCancel = context.WithCancel(s.ctx)
		s.runningRepairID = job.id
	} else if job.kind == "verify" {
		job.verifyCtx, s.runningVerifyCancel = context.WithCancel(s.ctx)
		s.runningVerifyID, s.runningVerifySlug = job.id, job.slug
	}
	return job, true
}
func (s *legacyScheduler) finish(job legacyJob, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishLocked(job, state)
}
func (s *legacyScheduler) finishLocked(job legacyJob, state string) {
	if job.id == s.runningRepairID && s.runningRepairCancel != nil {
		s.runningRepairCancel()
		s.runningRepairCancel = nil
		s.runningRepairID = ""
	}
	if job.id == s.runningVerifyID && s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
		s.runningVerifyCancel = nil
		s.runningVerifyID = ""
		s.runningVerifySlug = ""
	}
	delete(s.keys, job.key())
	s.status[job.id] = state
	s.completed = append(s.completed, job.id)
	if len(s.completed) > maxQueuedJobs {
		delete(s.status, s.completed[0])
		delete(s.navigation, s.completed[0])
		delete(s.repairViews, s.completed[0])
		s.completed = s.completed[1:]
	}
}
func (s *legacyScheduler) jobStatus(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status[id]
}
func (s *legacyScheduler) jobInfo(id string) jobNavigation {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.navigation[id]
	if info.back == "" {
		info.back = "/"
	}
	return info
}
func (s *legacyScheduler) cancelSlug(slug string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runningVerifySlug == slug && s.runningVerifyCancel != nil {
		s.runningVerifyCancel()
	}
	if cancel := s.active[slug]; cancel != nil {
		cancel()
	}
}
func (s *legacyScheduler) begin(slug string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	s.active[slug] = cancel
	s.mu.Unlock()
	ctx, closeMetadata := withMetadataScope(ctx)
	return ctx, func() { cancel(); closeMetadata(); s.mu.Lock(); delete(s.active, slug); s.mu.Unlock() }
}

func validNewLocator(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && validateLocator(u) == nil
}

// New archives never share a legacy folder or overwrite an occupied path.
// Create the empty index before the metadata; an interrupted creation leaves
// an unknown directory, not an auto-initialized existing subscription.
func createSubscription(ctx context.Context, client HTTPClient, dataDir, locator string) (string, error) {
	if _, checked := client.(*checkedClient); checked && !validNewLocator(locator) {
		return "", errOutboundPolicy
	}
	feed, err := FetchFeed(client, locator)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	meta := &PodcastMeta{FeedURL: locator, Title: feed.Channel.Title, Author: feed.Channel.Author(), Description: feed.Channel.Description, ImageURL: feed.Channel.ImageURL(), AddedAt: time.Now().UTC()}
	idx := &EpisodeIndex{}
	if _, err := mergeLegacyFeed(meta, idx, feed); err != nil {
		return "", err
	}
	// The coordinator is the sole creator, including OPML and manual add.
	// Exact duplicate subscriptions are not silently created a second time.
	list, err := ListPodcasts(dataDir)
	if err != nil {
		return "", err
	}
	for _, p := range list {
		if p.FeedURL == locator {
			return "", errOccupied
		}
	}
	classifyMetadata(meta, idx)
	base := publicFolderName(meta)
	slug := base
	for i := 0; i < 3; i++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		err = mkdirArchivePodcast(dataDir, slug)
		if err == nil {
			break
		}
		if !errors.Is(err, errOccupied) {
			return "", err
		}
		suffix, e := randomName("")
		if e != nil {
			return "", errLegacyState
		}
		slug = base + "-" + suffix[:12]
	}
	if err != nil {
		return "", err
	}
	dir := PodcastDir(dataDir, slug)
	if err := SaveIndex(dir, idx); err != nil {
		return "", errLegacyState
	}
	if err := SaveMeta(dir, meta); err != nil {
		return "", errLegacyState
	}
	return slug, nil
}

func (s *legacyScheduler) refresh(slug string, budget *passBudget, expected *legacyJob) bool {
	if s.app.Roots != nil {
		return s.refreshV2(slug, budget, expected)
	}
	if !budget.attempt() {
		return false
	}
	ctx, done := s.begin(slug)
	defer done()
	if expected != nil {
		unlock := lockPodcast(slug)
		meta, err := LoadMeta(PodcastDir(s.app.DataDir, slug))
		unlock()
		if err != nil || meta.Generation != expected.generation || meta.SourceGeneration != expected.sourceGeneration || meta.Paused {
			return false
		}
	}
	_, err := refreshPodcast(ctx, scopedClient(ctx, s.app.Client, budget), s.app.DataDir, slug)
	if err != nil {
		s.app.Heartbeat.Fail(slug)
		slog.Warn("feed refresh incomplete")
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	s.app.Heartbeat.Mark(slug, time.Now().UTC())
	return true
}

func (s *legacyScheduler) runJob(job legacyJob) {
	if job.isRepair() {
		s.runRepairJob(job)
		return
	}
	budget := newPassBudget(s.app.DataDir)
	success := false
	var readyID string
	switch job.kind {
	case "delete":
		if s.app.Roots == nil {
			s.finish(job, "failed")
			return
		}
		s.dispatchDeletion(job.slug, &job, false)
		return
	case "verify":
		if s.app.Roots == nil {
			break
		}
		ctx := job.verifyCtx
		if ctx == nil {
			ctx = s.ctx
		}
		report, e := verifyPodcast(ctx, s.app.Roots, job.slug, job.episode)
		state := report.Status
		if e != nil {
			state = "failed"
			if errors.Is(e, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				state = "cancelled"
			}
		}
		s.mu.Lock()
		info := s.navigation[job.id]
		info.verificationSummary = report.summary()
		s.navigation[job.id] = info
		s.finishLocked(job, state)
		s.mu.Unlock()
		return
	case "requalify":
		if s.app.Roots != nil {
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Minute)
			defer cancel()
			if s.retryBlocked(job.slug, "feed", s.retryNow()) {
				s.finish(job, "upstream retry deferred")
				return
			}
			ctx, activity := s.app.activity.begin(ctx, "Episode requalification", job.slug, job.episode)
			e := requalifyEpisode(ctx, s.app.Roots, scopedClient(ctx, s.app.Client, budget), job)
			activity.finish(activityOutcome(e, "Requalification complete"))
			if errors.Is(e, errUpstreamDeferred) {
				s.finish(job, "upstream retry deferred")
				return
			}
			success = e == nil
			if success {
				readyID = job.slug
			}
		}
	case "refresh":
		success = s.refresh(job.slug, budget, &job)
		if success {
			readyID = job.slug
		}
	case "add":
		var err error
		if s.app.Roots != nil {
			ctx, activity := s.app.activity.begin(s.ctx, "Subscription feed", "", "")
			readyID, err = createCatalogueSubscriptionWithPrivacy(ctx, s.app.Roots, scopedClient(ctx, s.app.Client, budget), job.locator, job.strictMetadata)
			if validRootBinding(readyID) {
				activity.update(func(v *acquisitionObservation) { v.Archive = publicID(readyID) })
			}
			activity.finish(activityOutcome(err, "Subscription created (not media acquisition)"))
		} else {
			_, err = createSubscription(s.ctx, scopedClient(s.ctx, s.app.Client, budget), s.app.DataDir, job.locator)
		}
		success = err == nil
	}
	state := "failed"
	if success {
		state = "complete"
	} else if s.ctx.Err() != nil {
		state = "cancelled"
	}
	if success && job.kind == "add" && readyID != "" {
		s.mu.Lock()
		s.navigation[job.id] = jobNavigation{back: "/podcasts/" + publicID(readyID), kind: "Subscription"}
		s.mu.Unlock()
	}
	s.finish(job, state)
	if s.app.Roots != nil && success && readyID != "" {
		s.mediaReady[readyID] = true
		s.mediaDue = true
	}
}

func (s *legacyScheduler) poll() {
	if s.app.Roots != nil {
		started := time.Now()
		// Only expired unapproved previews are cleaned here. No publication.
		ctx, cancel := context.WithTimeout(s.ctx, min(max(s.pollInterval, time.Second), verificationTimeout))
		if e := expireRepairPreviews(ctx, s.app.Roots, started); e != nil {
			slog.Warn("repair preview cleanup incomplete")
		}
		cancel()
		if s.app.Roots.catalogue.recoveryRequired() {
			return
		}
		s.pollV2()
		s.nativeScheduledVerification(started)
		return
	}
	list, err := ListPodcasts(s.app.DataDir)
	if err != nil {
		slog.Warn("archive enumeration incomplete")
		return
	}
	s.app.Heartbeat.RetainPodcasts(list)
	if len(list) == 0 {
		return
	}
	// Rotate the starting point so a bounded pass does not starve later feeds.
	i := s.cursor % len(list)
	list = append(append([]PodcastMeta(nil), list[i:]...), list[:i]...)
	s.cursor = (s.cursor + max(1, min(len(list), 25))) % len(list)
	budget := newPassBudget(s.app.DataDir)
	var ready []PodcastMeta
	live := make(map[string]bool, len(list))
	for _, p := range list {
		live[p.Slug] = true
	}
	for k := range s.retries {
		if !live[k] {
			delete(s.retries, k)
		}
	}
	attempted := 0
	for _, p := range list {
		if s.ctx.Err() != nil {
			return
		}
		if p.Paused || p.Invalid || time.Now().Before(s.retries[p.Slug].next) {
			continue
		}
		attempted++
		if s.refresh(p.Slug, budget, nil) {
			delete(s.retries, p.Slug)
			ready = append(ready, p)
		} else {
			old := s.retries[p.Slug]
			old.failures = min(old.failures+1, 7)
			old.next = time.Now().Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
			s.retries[p.Slug] = old
		}
		// Feed work is finite independently of media attempts and transfer budget.
		if attempted >= 25 {
			break
		}
	}
	for k := range s.mediaRetries {
		if !live[k] {
			delete(s.mediaRetries, k)
		}
	}
	// Cover work is separate from media, but shares the pass byte/disk budget.
	for _, p := range ready {
		if s.ctx.Err() != nil {
			return
		}
		s.cover(p.Slug, budget)
	}
	eligible := ready[:0]
	for _, p := range ready {
		if !time.Now().Before(s.mediaRetries[p.Slug].next) {
			eligible = append(eligible, p)
		}
	}
	for slug, ok := range downloadPassControlled(s.ctx, s.app.Client, s.app.DataDir, s.app.DownloadWorkers, budget, eligible, s.begin) {
		if ok {
			delete(s.mediaRetries, slug)
		} else {
			old := s.mediaRetries[slug]
			old.failures = min(old.failures+1, 7)
			old.next = time.Now().Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
			s.mediaRetries[slug] = old
		}
	}
}

func (s *legacyScheduler) cover(slug string, budget *passBudget) {
	release, err := budget.reserveDisk(3 * maxCoverBytes)
	if err != nil {
		return
	}
	defer release()
	ctx, done := s.begin(slug)
	defer done()
	dir := PodcastDir(s.app.DataDir, slug)
	unlock := lockPodcast(slug)
	meta, err := LoadMeta(dir)
	unlock()
	if err != nil || meta.Paused || meta.ImageURL == "" {
		return
	}
	// Existing artwork is read-only. Unknown/invalid files are never replaced.
	if d, err := openArchiveDir(dir); err == nil {
		var occupied bool
		occupied = pathExistsAt(d, coverFilename)
		d.Close()
		if occupied {
			return
		}
	}
	if !budget.attempt() {
		return
	}
	stage, err := prepareCover(scopedClient(ctx, s.app.Client, budget), dir, meta.ImageURL)
	if err != nil {
		slog.Warn("cover acquisition incomplete")
		return
	}
	defer stage.closeOwned("cover")
	defer lockPodcast(slug)()
	current, err := LoadMeta(dir)
	if err != nil || ctx.Err() != nil || current.Paused || current.Generation != meta.Generation || current.SourceGeneration != meta.SourceGeneration || current.ImageURL != meta.ImageURL {
		return
	}
	if err := stage.publishContext(ctx, "cover", coverFilename); err != nil {
		slog.Warn("cover publication incomplete")
	}
}

func (s *legacyScheduler) run(interval time.Duration) {
	s.pollInterval = interval
	if s.app.Roots != nil {
		s.runNative(interval, time.Minute)
		return
	}
	s.poll()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.poll()
			continue
		default:
		}
		if job, ok := s.pop(); ok {
			s.runJob(job)
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.poll()
		case <-s.wake:
		}
	}
}

// Native work uses one coordinator for acquisition, polling and management.
// One scoped deletion worker can carry approved work between turns; its
// results and scheduling state remain coordinator-owned. Each cycle services
// at most one queued job, one feed request,
// one due recovery pass and one ready podcast. Overdue ticks coalesce; they
// never displace other classes or restart a partly completed bounded pass.
func (s *legacyScheduler) runNative(interval, continuationInterval time.Duration) {
	s.pollInterval = interval
	s.deletionResults = make(chan deletionWorkResult, 1)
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
	pollTicker := time.NewTicker(interval)
	s.app.activity.tick(time.Now().Add(interval))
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
	var pendingVerification, mediaVerification time.Time
	invalidateMedia := func(id string) {
		if media != nil && id != "" {
			delete(media.inventoried, id)
			delete(media.coverDone, id)
			delete(media.blocked, id)
		}
	}
	for s.ctx.Err() == nil {
		if s.deletionActive {
			select {
			case result := <-s.deletionResults:
				s.deletionActive = false
				s.applyDeletionResult(result)
			default:
			}
		}
		s.drainNativeRemovals()
		// Coalesce a due pass while the deletion worker is occupied; alternate
		// ordinary and held work when both are due. Do not lose an overdue tick.
		servicedDeletion := false
		if !s.deletionActive && (s.deletionDue || s.deletionHeldDue) {
			if s.deletionHeldDue && (!s.deletionDue || s.deletionPreferHeld) {
				s.retryHeldDeletion(s.ctx)
				s.deletionPreferHeld = false
			} else {
				s.deletionPass()
				s.deletionPreferHeld = true
			}
			servicedDeletion = true
		}
		select {
		case tick := <-pollTicker.C:
			s.app.activity.tick(tick.Add(interval))
			pollDue = true
		default:
		}
		select {
		case <-continuationTicker.C:
			continuationDue = true
		default:
		}
		worked := servicedDeletion
		if job, ok := s.pop(); ok {
			s.runJob(job)
			invalidateMedia(job.slug)
			worked = true
		}
		if s.ctx.Err() != nil {
			return
		}
		if poll == nil && pollDue {
			pollDue = false
			s.app.activity.pass(true)
			started := time.Now()
			ctx, cancel := context.WithTimeout(s.ctx, min(max(interval, time.Second), verificationTimeout))
			if e := expireRepairPreviews(ctx, s.app.Roots, started); e != nil {
				slog.Warn("repair preview cleanup incomplete")
			}
			cancel()
			if !s.app.Roots.catalogue.recoveryRequired() {
				poll = s.startPollV2()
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
			done := s.stepPollV2(poll)
			if poll.attempted != before {
				invalidateMedia(poll.last)
			}
			if done {
				s.app.activity.pass(false)
				pendingBudget = poll.budget
				pendingVerification = poll.started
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
		if companionScan {
			ids, next, err := dueCompanionPodcastPage(s.ctx, s.app.Roots.catalogue, companionNow, companionAfter)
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
		if media == nil && s.mediaDue {
			s.mediaDue = false
			if pendingBudget == nil {
				pendingBudget = newPassBudget(anchorDir(s.app.Roots.media))
			}
			media = s.startMediaV2(pendingBudget)
			pendingBudget = nil
			mediaVerification, pendingVerification = pendingVerification, time.Time{}
			if media == nil && !mediaVerification.IsZero() {
				s.nativeScheduledVerification(mediaVerification)
				mediaVerification = time.Time{}
			}
			worked = true
		}
		if media != nil {
			if s.stepMediaV2(media) {
				media = nil
				if !mediaVerification.IsZero() {
					s.nativeScheduledVerification(mediaVerification)
					mediaVerification = time.Time{}
				}
			}
			worked = true
		}
		if worked {
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case tick := <-pollTicker.C:
			s.app.activity.tick(tick.Add(interval))
			pollDue = true
		case <-continuationTicker.C:
			continuationDue = true
		case <-s.wake:
		}
	}
}

// Scheduled verification remains an idle, interval- and byte-bounded pass.
// Explicit queued verification is serviced regardless of poll overrun.
func (s *legacyScheduler) nativeScheduledVerification(started time.Time) {
	remaining := s.pollInterval - time.Since(started)
	if s.ctx.Err() != nil || s.app.Roots.catalogue.recoveryRequired() || s.verifyInterval == 0 || remaining <= 0 || s.hasQueued() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, min(remaining, verificationTimeout))
	defer cancel()
	if e := scheduledVerification(ctx, s.app.Roots, s.verifyInterval, time.Now(), verificationPassBytes, s.hasQueued); e != nil {
		slog.Warn("scheduled verification incomplete")
	}
}

// Cancellation applies only to verification jobs, never acquisition/repair.
func (s *legacyScheduler) cancelVerify(id string) bool {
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
		s.queue[len(s.queue)-1] = legacyJob{}
		s.queue = s.queue[:len(s.queue)-1]
		s.finishLocked(job, "cancelled")
		return true
	}
	return false
}

// Never cancel an approved or confirmation job. A cancelled preparation may
// leave partial private evidence held for restart, not publication authority.
func (s *legacyScheduler) cancelRepairJob(id, authority string) bool {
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
			s.queue[len(s.queue)-1] = legacyJob{}
			s.queue = s.queue[:len(s.queue)-1]
			s.finishLocked(job, "cancelled")
			return true
		}
	}
	return false
}
