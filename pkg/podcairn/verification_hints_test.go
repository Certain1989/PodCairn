package podcairn

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"
)

func hintForTest(podcast, object, digest string) verificationHint {
	return verificationHint{key: verificationHintKey{archive: "archive", podcast: podcast, object: object, digest: digest, class: verificationClassAudio, size: 10}, reasons: 1}
}
func TestVerificationHintQueueDeduplicatesExpiresAndReplacesBaseline(t *testing.T) {
	var q verificationHintQueue
	now := time.Now()
	h := hintForTest("podcast", "episode", "digest-a")
	if !q.enqueue(h, now) {
		t.Fatal("initial hint dropped")
	}
	h.reasons = 2
	if !q.enqueue(h, now.Add(time.Minute)) {
		t.Fatal("duplicate not coalesced")
	}
	if q.len() != 1 {
		t.Fatal(q.len())
	}
	q.mu.Lock()
	stored := q.entries[h.key]
	coalesced := q.coalesced.Load()
	q.mu.Unlock()
	if stored.reasons != 3 || !stored.expires.Equal(now.Add(verificationHintTTL)) || coalesced != 1 {
		t.Fatal(stored, coalesced)
	}
	newer := hintForTest("podcast", "episode", "digest-b")
	if !q.enqueue(newer, now.Add(2*time.Minute)) {
		t.Fatal("current baseline did not replace stale target")
	}
	if q.len() != 1 {
		t.Fatal(q.len())
	}
	if _, ok := q.peek(now.Add(verificationHintTTL + 3*time.Minute)); ok {
		t.Fatal("expired hint remained eligible")
	}
}
func TestVerificationHintQueueCapsAndDoesNotEvictAcceptedEntries(t *testing.T) {
	var q verificationHintQueue
	now := time.Now()
	for i := 0; i < verificationHintPerPodcast; i++ {
		h := hintForTest("p", "e"+string(rune('a'+i)), "digest")
		if !q.enqueue(h, now) {
			t.Fatalf("hint %d dropped", i)
		}
	}
	if q.enqueue(hintForTest("p", "overflow", "digest"), now) {
		t.Fatal("per-podcast cap exceeded")
	}
	if q.len() != verificationHintPerPodcast {
		t.Fatal("accepted queue entries were evicted")
	}
	q.clear()
	for i := 0; i < verificationHintBurst; i++ {
		h := hintForTest("p"+string(rune(i+1)), "e", "digest")
		if !q.enqueue(h, now) {
			t.Fatalf("burst token %d dropped", i)
		}
	}
	if q.enqueue(hintForTest("another", "e", "digest"), now) {
		t.Fatal("burst rate limit ignored")
	}
	if q.len() != int(verificationHintBurst) {
		t.Fatal(q.len())
	}
}

func TestVerificationHintQueueGlobalCapacity(t *testing.T) {
	var q verificationHintQueue
	base := time.Now()
	for i := 0; i < verificationHintCapacity; i++ {
		now := base.Add(time.Duration(i/64) * 2 * time.Minute)
		h := hintForTest("podcast-"+strconv.Itoa(i), "episode", "digest")
		if !q.enqueue(h, now) {
			t.Fatalf("global capacity entry %d dropped", i)
		}
	}
	if got := q.len(); got != verificationHintCapacity {
		t.Fatal("global queue bound incorrect", got)
	}
	if q.enqueue(hintForTest("podcast-overflow", "episode", "digest"), base.Add(31*time.Minute)) {
		t.Fatal("global queue capacity exceeded")
	}
	if got := q.len(); got != verificationHintCapacity {
		t.Fatal("full queue evicted an accepted hint", got)
	}
}
func TestVerificationHintQueueEnqueueDoesNotWaitForLock(t *testing.T) {
	var q verificationHintQueue
	q.mu.Lock()
	started := time.Now()
	ok := q.enqueue(hintForTest("p", "e", "d"), started)
	elapsed := time.Since(started)
	q.mu.Unlock()
	if ok || elapsed > 50*time.Millisecond || q.dropped.Load() != 1 {
		t.Fatalf("enqueue blocked on mutex: %t %s", ok, elapsed)
	}
}

func TestVerificationHintQueueHonorsTurnByteAllowance(t *testing.T) {
	var q verificationHintQueue
	now := time.Now()
	large := hintForTest("p", "large", "d")
	large.key.size = 9
	small := hintForTest("p", "small", "d")
	small.key.size = 4
	if !q.enqueue(large, now) || !q.enqueue(small, now) {
		t.Fatal("hints were not admitted")
	}
	if _, ok := q.peekWithin(now, 8); !ok {
		t.Fatal("queue did not select a hint that fits the remaining allowance")
	}
	oversized := hintForTest("p", "oversized", "d")
	oversized.key.size = verificationHintByteCap + 1
	if q.enqueue(oversized, now) {
		t.Fatal("hint larger than one quarter-budget was admitted")
	}
}

func TestVerificationHintQuantumUsesConfiguredVerificationBudget(t *testing.T) {
	objects, bytes, duration := verificationHintQuantumLimits(verificationPassBudget{bytes: 64 << 20, objects: 1, duration: time.Minute})
	if objects != 0 || bytes != 16<<20 || duration != 15*time.Second {
		t.Fatalf("small configured pass budget yielded hint quantum %d objects/%d bytes", objects, bytes)
	}
	objects, bytes, duration = verificationHintQuantumLimits(defaultVerificationPassBudget())
	if objects != 8 || bytes != verificationHintByteCap || duration != defaultVerificationPassBudget().duration/4 {
		t.Fatalf("default hint quantum %d objects/%d bytes", objects, bytes)
	}
}

func TestVerificationHintWindowDoesNotResetOnPassCompletion(t *testing.T) {
	s := &archiveScheduler{hintQuantumCount: 1, hintBytesQuantum: 1024, hintDurationQuantum: time.Second}
	now := time.Now()
	s.hintWindow = verificationHintWindow{anchor: catalogueDeadline(now), started: now}
	s.applyVerificationWindow(verificationWindowResult{anchor: sql.NullInt64{Int64: s.hintWindow.anchor, Valid: true}, complete: true, finished: now.Add(time.Second)})
	if s.hintQuantumCount != 1 || s.hintBytesQuantum != 1024 || s.hintDurationQuantum != time.Second {
		t.Fatal("pass completion replenished the hint allowance")
	}
}

func TestRSSHintDispatchUsesTrackedMediaLane(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	app := &App{Roots: r}
	s := newScheduler(context.Background(), app)
	s.rssHintsEnabled = true
	s.verifyInterval = 24 * time.Hour
	s.mediaResults = make(chan mediaWorkResult, 1)
	h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: testEpisodeID, digest: strings.Repeat("a", 64), class: verificationClassAudio, size: 10}}
	if !s.rssHints.enqueue(h, time.Now()) {
		t.Fatal("hint enqueue failed")
	}
	now := time.Now()
	s.dispatchMedia(nil, mediaWork{hint: &h, hintStarted: now, hintDeadline: now.Add(time.Second)})
	if s.mediaActive == "" {
		t.Fatal("asynchronous RSS hint did not claim the shared lane")
	}
	select {
	case result := <-s.mediaResults:
		s.mediaActive = ""
		s.applyMediaResult(nil, result)
	case <-time.After(5 * time.Second):
		t.Fatal("RSS hint worker result was not joined")
	}
	if s.rssHints.len() != 0 {
		t.Fatal("joined hint was not finished in coordinator result handling")
	}
}

// Real coordinator dispatch, real durable reservations and checked companion
// observations. A hint must debit the same budget as an ordinary turn.
func TestVerificationHintSharedCoordinatorBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		budget      verificationPassBudget
		wantObjects int64
		wantBytes   int64
	}{
		{"object-limit", verificationPassBudget{bytes: 64, objects: 4, duration: time.Minute}, 4, 16},
		{"byte-limit", verificationPassBudget{bytes: 16, objects: 16, duration: time.Minute}, 4, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _ := companionPendingFixture(t, "")
			body := []byte("note")
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				for i := 1; i <= 6; i++ {
					id := strings.Repeat(strconv.Itoa(i), 64)
					if _, err := tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,body,sha256,storage_kind) VALUES(?,?,'notes','inline:synthetic','text/plain','en',0,0,'retained',?,?,'inline')`, id, testPodcastID, body, catalogueDigest(body)); err != nil {
						return err
					}
				}
				return nil
			}))
			n, err := loadNotificationSettings(ctx, r.catalogue)
			catMust(t, err)
			catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: n.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: true}))
			s := newScheduler(ctx, &App{Roots: r})
			s.verifyInterval, s.verifyPassBudget, s.rssHintsEnabled = time.Hour, tc.budget, true
			h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: strings.Repeat("6", 64), digest: catalogueDigest(body), size: 4, class: verificationClassCompanion}}
			s.enqueueRSSHint(ctx, h)
			s.hintOpportunities = 4
			if s.tryDispatchRSSHint(nil, time.Now()) {
				t.Fatal("hint spent budget before ordinary interval admission")
			}
			s.dispatchMedia(nil, mediaWork{verification: true})
			if !s.tryDispatchRSSHint(nil, time.Now()) {
				t.Fatal("eligible hint not dispatched")
			}
			state, err := readVerificationWindow(ctx, r.catalogue)
			catMust(t, err)
			if state.objects != 2 || state.bytes != 8 {
				t.Fatalf("ordinary + hint not charged exactly once: %+v", state)
			}
			var cursor string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT verification_companion_cursor FROM archive`).Scan(&cursor)
			}))
			if cursor != strings.Repeat("1", 64) {
				t.Fatal("hint advanced the periodic cursor", cursor)
			}
			for i := 0; i < 8 && s.hintWindow.completed.IsZero(); i++ {
				s.dispatchMedia(nil, mediaWork{verification: true})
			}
			state, err = readVerificationWindow(ctx, r.catalogue)
			catMust(t, err)
			if !state.complete || state.objects != tc.wantObjects || state.bytes != tc.wantBytes {
				t.Fatalf("combined envelope not enforced: %+v", state)
			}
			var observed int
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_verifications WHERE status='verified'`).Scan(&observed)
			}))
			if observed != 4 {
				t.Fatalf("actual observations=%d want 4", observed)
			}
			s.enqueueRSSHint(ctx, h)
			s.hintOpportunities = 4
			if s.tryDispatchRSSHint(nil, time.Now()) {
				t.Fatal("pass completion replenished the shared budget")
			}
			newScheduler := newScheduler(ctx, &App{Roots: r})
			newScheduler.verifyInterval, newScheduler.verifyPassBudget, newScheduler.rssHintsEnabled = time.Hour, tc.budget, true
			newScheduler.enqueueRSSHint(ctx, h)
			newScheduler.hintOpportunities = 4
			if newScheduler.tryDispatchRSSHint(nil, time.Now()) {
				t.Fatal("restart replenished the hint budget")
			}
			catMust(t, r.catalogue.fullIntegrity(ctx))
		})
	}
}

func TestVerificationHintFailedReservationAndTimeRemainCharged(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	n, err := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, err)
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: n.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: true}))
	s := newScheduler(ctx, &App{Roots: r})
	s.verifyInterval, s.rssHintsEnabled = time.Hour, true
	s.verifyPassBudget = verificationPassBudget{bytes: 64, objects: 4, duration: time.Minute}
	s.dispatchMedia(nil, mediaWork{verification: true})
	h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: testEpisodeID, digest: strings.Repeat("a", 64), size: 10, class: verificationClassAudio}}
	s.enqueueRSSHint(ctx, h)
	w, ok := s.reserveRSSHint(ctx, time.Now())
	if !ok {
		t.Fatal("fresh completed interval had no spare hint allowance")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	v := s.executeMedia(cancelled, w)
	s.applyMediaResult(nil, v)
	state, err := readVerificationWindow(ctx, r.catalogue)
	catMust(t, err)
	if state.bytes != 10 || state.objects != 1 || s.hintQuantumCount != 1 {
		t.Fatalf("cancellation refunded a hint reservation: %+v", state)
	}
	s.enqueueRSSHint(ctx, h)
	if _, ok := s.reserveRSSHint(ctx, time.Now()); ok {
		t.Fatal("canceled attempt replenished quarter share")
	}
	// The reserved time share does not restart at pass completion, nor
	// can hints run after the interval boundary.
	s.hintWindow.postPassDuration = time.Minute
	if s.hintTimeRemaining(time.Now(), s.verifyPassBudget) > 0 {
		t.Fatal("spent ordinary + hint time was replenished")
	}
	if s.hintTimeRemaining(s.hintWindow.started.Add(time.Hour+time.Second), s.verifyPassBudget) > 0 {
		t.Fatal("hint outlived its interval")
	}
}

func TestVerificationHintReceiverRevisionAdmission(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	s := newScheduler(ctx, &App{Roots: r})
	s.verifyInterval, s.rssHintsEnabled = time.Hour, true
	s.dispatchMedia(nil, mediaWork{verification: true})
	h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: testEpisodeID, digest: strings.Repeat("a", 64), size: 10, class: verificationClassAudio}}
	change := func(enabled bool) {
		n, e := loadNotificationSettings(ctx, r.catalogue)
		catMust(t, e)
		catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: n.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: enabled}))
	}
	s.enqueueRSSHint(ctx, h)
	if s.rssHints.len() != 0 {
		t.Fatal("unconfigured receiver admitted work")
	}
	change(true)
	s.enqueueRSSHint(ctx, h)
	old, ok := s.rssHints.peek(time.Now())
	if !ok || old.key.policy == "" {
		t.Fatal("enabled receiver not admitted")
	}
	change(false)
	s.enqueueRSSHint(ctx, h)
	if s.rssHints.len() != 1 {
		t.Fatal("disabled receiver admitted a fresh hint")
	}
	change(true)
	if _, ok := s.reserveRSSHint(ctx, time.Now()); ok || s.rssHints.len() != 0 {
		t.Fatal("old receiver revision survived disable/re-enable")
	}
	before, e := readVerificationWindow(ctx, r.catalogue)
	catMust(t, e)
	if before.objects != 0 || before.bytes != 0 {
		t.Fatal("stale hint reserved budget")
	}
	s.enqueueRSSHint(ctx, h)
	fresh, ok := s.rssHints.peek(time.Now())
	if !ok || fresh.key.policy == old.key.policy {
		t.Fatal("new receiver revision not admitted")
	}
	// Revocation after reservation still prevents a checked observation;
	// the reserved attempt must remain charged.
	w, ok := s.reserveRSSHint(ctx, time.Now())
	if !ok {
		t.Fatal("fresh hint not reserved")
	}
	change(false)
	v := s.executeMedia(ctx, w)
	s.applyMediaResult(nil, v)
	after, e := readVerificationWindow(ctx, r.catalogue)
	catMust(t, e)
	if after.objects != 1 || after.bytes != 10 || s.rssHints.len() != 0 {
		t.Fatal("revoked admitted work was not conservatively accounted", after)
	}
}
