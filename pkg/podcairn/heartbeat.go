package podcairn

import (
	"strconv"
	"sync"
	"time"
)

// PollHeartbeat records when each podcast was last polled.
//
// This is deliberately in memory and never persisted. Persisting a timestamp
// for every poll would create needless catalogue writes even when the feed
// has not changed. The next eligible poll repopulates the observation; a
// missing heartbeat after restart is unknown.
type PollHeartbeat struct {
	mu     sync.RWMutex
	times  map[string]time.Time
	failed map[string]string // the reason of the last failure
}

func NewPollHeartbeat() *PollHeartbeat {
	return &PollHeartbeat{times: make(map[string]time.Time), failed: make(map[string]string)}
}

// Mark records that the podcast was polled at time t.
func (h *PollHeartbeat) Mark(slug string, t time.Time) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.times[slug] = t
	delete(h.failed, slug)
}

// LastPolled returns when the podcast was last polled in this process, and
// whether it has been polled at all.
func (h *PollHeartbeat) LastPolled(slug string) (time.Time, bool) {
	if h == nil {
		return time.Time{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	t, ok := h.times[slug]
	return t, ok
}

// Forget drops a podcast's entry, for when the podcast is deleted.
func (h *PollHeartbeat) Forget(slug string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.times, slug)
	delete(h.failed, slug)
}

func (h *PollHeartbeat) Fail(slug, reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed == nil {
		h.failed = make(map[string]string)
	}
	h.failed[slug] = reason
}
func (h *PollHeartbeat) Failed(slug string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, failed := h.failed[slug]
	return failed
}

// FeedProblem says in a sentence what about the feed itself kept the last look
// from succeeding, so that it is not taken for a passing network fault.
func (h *PollHeartbeat) FeedProblem(slug string, limits resourceBudgets) string {
	if h == nil {
		return ""
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	switch h.failed[slug] {
	case "feed-capacity-limit":
		return "The feed is larger than the settings allow, so new episodes are not read. Allowed are " + settingText("FEED_MAX_BYTES", strconv.Itoa(limits.FeedBytes)) +
			" (“Largest publisher feed”) and " + groupDigits(strconv.Itoa(limits.FeedItems)) + " episodes (“Most episodes in one feed”). Raise the one that is too small in the settings."
	case "unreadable-document":
		return "The feed’s address did not return a podcast feed that can be read."
	}
	return ""
}

// Read both process-local observations under one lock. Neither a missing
// heartbeat nor a process restart constitutes proof of source health.
func (h *PollHeartbeat) observation(id string) (time.Time, bool, bool) {
	if h == nil {
		return time.Time{}, false, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	at, ok := h.times[id]
	_, failed := h.failed[id]
	return at, ok, failed
}
