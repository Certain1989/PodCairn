package podcairn

import (
	"sync"
	"testing"
	"time"
)

func TestPollHeartbeatMarkAndRead(t *testing.T) {
	h := NewPollHeartbeat()

	if _, ok := h.LastPolled("never"); ok {
		t.Error("LastPolled reported a time for an unpolled podcast")
	}

	now := time.Now().UTC()
	h.Mark("show", now)

	got, ok := h.LastPolled("show")
	if !ok {
		t.Fatal("LastPolled reported no time after Mark")
	}
	if !got.Equal(now) {
		t.Errorf("LastPolled = %v, want %v", got, now)
	}
}

func TestPollHeartbeatForget(t *testing.T) {
	h := NewPollHeartbeat()
	h.Mark("show", time.Now().UTC())
	h.Forget("show")

	if _, ok := h.LastPolled("show"); ok {
		t.Error("LastPolled reported a time after Forget")
	}
}

// The poller and HTTP handlers touch the heartbeat concurrently, so it must be
// safe under -race.
func TestPollHeartbeatConcurrentAccess(t *testing.T) {
	h := NewPollHeartbeat()
	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			slug := string(rune('a' + i))
			for range 50 {
				h.Mark(slug, time.Now().UTC())
				h.LastPolled(slug)
				h.LastPolled("other")
			}
		})
	}
	wg.Wait()
}

// A nil heartbeat must be usable, so tests and any caller that does not set one
// get an unknown process-local observation rather than a panic.
func TestPollHeartbeatNilIsSafe(t *testing.T) {
	var h *PollHeartbeat

	h.Mark("show", time.Now().UTC())
	h.Forget("show")
	if _, ok := h.LastPolled("show"); ok {
		t.Error("nil heartbeat reported a poll time")
	}
}

// A successful poll clears the recorded process-local failure. Forget
// removes both observations when a subscription is retired or deleted.
func TestPollHeartbeatLifecycle(t *testing.T) {
	h := NewPollHeartbeat()
	const id = "synthetic"
	h.Fail(id, "")
	if _, ok, failed := h.observation(id); ok || !failed {
		t.Fatal("wrong failure observation")
	}
	now := time.Now().UTC()
	h.Mark(id, now)
	if at, ok, failed := h.observation(id); !ok || failed || !at.Equal(now) {
		t.Fatal("successful poll did not replace failure")
	}
	h.Fail(id, "")
	h.Forget(id)
	if _, ok, failed := h.observation(id); ok || failed {
		t.Fatal("forget did not remove both observations")
	}
}
