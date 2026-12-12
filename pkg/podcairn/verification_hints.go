package podcairn

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	verificationHintCapacity   = 1024
	verificationHintPerPodcast = 64
	verificationHintTTL        = time.Hour
	verificationHintRate       = 32.0 / 60.0
	verificationHintBurst      = 64.0
	verificationHintByteCap    = 256 << 20
)

type verificationHintKey struct {
	archive, podcast, object, digest, policy string
	class                                    int
	size                                     int64
}
type verificationHint struct {
	key                   verificationHintKey
	reasons               uint8
	queued, expires, next time.Time
}
type verificationHintQueue struct {
	mu                 sync.Mutex
	entries            map[verificationHintKey]verificationHint
	order              []verificationHintKey
	byPodcast          map[string]int
	tokens             float64
	last               time.Time
	dropped, coalesced atomic.Uint64
}

// enqueue never waits for a concurrent request. It stores only archive-bound
// canonical identities and baseline evidence; no paths, URLs or request data.
func (q *verificationHintQueue) enqueue(h verificationHint, now time.Time) bool {
	if h.key.archive == "" || h.key.podcast == "" || h.key.object == "" || h.key.digest == "" || h.key.size <= 0 || h.key.size > verificationHintByteCap {
		saturatingAtomicIncrement(&q.dropped)
		return false
	}
	if !q.mu.TryLock() {
		saturatingAtomicIncrement(&q.dropped)
		return false
	}
	defer q.mu.Unlock()
	if q.entries == nil {
		q.entries = make(map[verificationHintKey]verificationHint)
		q.byPodcast = make(map[string]int)
		q.tokens = verificationHintBurst
		q.last = now
	}
	q.expire(now)
	if old, ok := q.entries[h.key]; ok {
		old.reasons |= h.reasons
		q.entries[h.key] = old
		saturatingAtomicIncrement(&q.coalesced)
		return true
	}
	elapsed := now.Sub(q.last).Seconds()
	if elapsed > 0 {
		q.tokens = min(verificationHintBurst, q.tokens+elapsed*verificationHintRate)
		q.last = now
	}
	if q.tokens < 1 {
		saturatingAtomicIncrement(&q.dropped)
		return false
	}
	// The newest authorized evidence may replace stale evidence for that same
	// target. Other accepted entries are never evicted to make room.
	for k := range q.entries {
		if k.archive == h.key.archive && k.podcast == h.key.podcast && k.object == h.key.object && k.class == h.key.class && k != h.key {
			delete(q.entries, k)
			q.removePodcast(k.podcast)
			q.removeOrder(k)
		}
	}
	if len(q.entries) >= verificationHintCapacity || q.byPodcast[h.key.podcast] >= verificationHintPerPodcast {
		saturatingAtomicIncrement(&q.dropped)
		return false
	}
	h.queued = now
	h.expires = now.Add(verificationHintTTL)
	h.next = now
	q.entries[h.key] = h
	q.order = append(q.order, h.key)
	q.byPodcast[h.key.podcast]++
	q.tokens--
	return true
}
func (q *verificationHintQueue) removeOrder(k verificationHintKey) {
	for i, v := range q.order {
		if v == k {
			q.order = append(q.order[:i], q.order[i+1:]...)
			return
		}
	}
}

func (q *verificationHintQueue) removePodcast(podcast string) {
	if q.byPodcast[podcast] <= 1 {
		delete(q.byPodcast, podcast)
		return
	}
	q.byPodcast[podcast]--
}

func (q *verificationHintQueue) expire(now time.Time) {
	for k, h := range q.entries {
		if !now.Before(h.expires) {
			delete(q.entries, k)
			q.removePodcast(k.podcast)
			q.removeOrder(k)
		}
	}
}
func (q *verificationHintQueue) peek(now time.Time) (verificationHint, bool) {
	return q.peekWithin(now, verificationHintByteCap)
}
func (q *verificationHintQueue) peekWithin(now time.Time, byteBudget int64) (verificationHint, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(now)
	for _, k := range q.order {
		if h, ok := q.entries[k]; ok && !now.Before(h.next) && h.key.size <= byteBudget {
			return h, true
		}
	}
	return verificationHint{}, false
}

// A changed receiver revision invalidates previously admitted hints. Do not
// reset rate tokens when removing stale entries.
func (q *verificationHintQueue) discardOtherPolicies(revision string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k := range q.entries {
		if k.policy != revision || revision == "" {
			delete(q.entries, k)
			q.removePodcast(k.podcast)
			q.removeOrder(k)
		}
	}
}
func (q *verificationHintQueue) finish(k verificationHintKey, err error, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	h, ok := q.entries[k]
	if !ok {
		return
	}
	if errors.Is(err, errWriterBusy) && now.Before(h.expires) {
		h.next = now.Add(30 * time.Second)
		q.entries[k] = h
		return
	}
	delete(q.entries, k)
	q.removePodcast(k.podcast)
	q.removeOrder(k)
}
func (q *verificationHintQueue) clear() {
	q.mu.Lock()
	q.entries = nil
	q.order = nil
	q.byPodcast = nil
	q.mu.Unlock()
}
func (q *verificationHintQueue) len() int { q.mu.Lock(); defer q.mu.Unlock(); return len(q.entries) }
func saturatingAtomicIncrement(v *atomic.Uint64) {
	for old := v.Load(); old < ^uint64(0); old = v.Load() {
		if v.CompareAndSwap(old, old+1) {
			return
		}
	}
}
