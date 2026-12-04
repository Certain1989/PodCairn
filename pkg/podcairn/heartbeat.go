package podcairn

import (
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
	failed map[string]bool
}

func NewPollHeartbeat() *PollHeartbeat {
	return &PollHeartbeat{times: make(map[string]time.Time), failed: make(map[string]bool)}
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

func (h *PollHeartbeat) Fail(slug string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed == nil {
		h.failed = make(map[string]bool)
	}
	h.failed[slug] = true
}
func (h *PollHeartbeat) Failed(slug string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.failed[slug]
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
	return at, ok, h.failed[id]
}
