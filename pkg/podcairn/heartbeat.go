package podcairn

import (
	"maps"
	"sync"
	"time"
)

// PollHeartbeat records when each podcast was last polled.
//
// This is deliberately in memory and never persisted. Writing a timestamp on
// every poll rewrites the podcast's meta file even when the feed has not
// changed, which on a spinning disk forces a journal commit and blocks
// spindown (issue #8). Losing the times on restart costs nothing: the poller
// runs immediately at startup, so every entry is repopulated within seconds.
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

// RetainPodcasts drops every entry that does not correspond to one of the given
// podcasts. Callers already hold a ListPodcasts result; this saves them building
// the slug set themselves.
func (h *PollHeartbeat) RetainPodcasts(podcasts []PodcastMeta) {
	if h == nil {
		return
	}
	live := make(map[string]struct{}, len(podcasts))
	for _, p := range podcasts {
		live[p.Slug] = struct{}{}
	}
	h.Retain(live)
}

// Retain drops every entry whose slug is not in keep.
//
// Marks and deletes race by nature: the poller and the refresh handler both
// mark after releasing the per-podcast lock, so a delete landing in that gap is
// followed by a Mark that resurrects the slug. Rather than widening locks
// across those paths, the map is reconciled against the authoritative podcast
// list on read. That also stops a re-added podcast inheriting a poll time from
// its predecessor.
func (h *PollHeartbeat) Retain(keep map[string]struct{}) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.failed, func(slug string, _ bool) bool { _, ok := keep[slug]; return !ok })
	maps.DeleteFunc(h.times, func(slug string, _ time.Time) bool {
		_, ok := keep[slug]
		return !ok
	})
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
