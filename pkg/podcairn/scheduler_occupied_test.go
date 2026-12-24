package podcairn

import (
	"testing"
	"time"
)

// A podcast whose private original is being examined keeps its feed check: it
// waits for the end of that recording instead of failing as busy or waiting for
// the next pass. A download only delays checks that were asked for.
func TestFeedCheckWaitsForMediaLane(t *testing.T) {
	for _, promotion := range []bool{false, true} {
		app, id := nativeManagementApp(t, nativeManagementFeed)
		s := app.scheduler
		s.pollInterval, s.pollEvery = time.Hour, time.Hour
		s.mediaActive = id
		if promotion {
			s.mediaActive, s.mediaPromotes = "protected-promotion", id
		}
		pass := func() {
			p := s.startPoll()
			if p == nil {
				t.Fatal("no pass")
			}
			for !s.stepPoll(p) {
			}
		}
		pass()
		pass()
		if !promotion {
			if len(s.queue) != 0 {
				t.Fatal("feed check queued during a download")
			}
			m := metaOf(t, app, id)
			s.queueFeedCheck(id, m.Generation, m.SourceGeneration)
		}
		if len(s.queue) != 1 || s.queue[0].kind != "refresh" || s.queue[0].podcastID != id {
			t.Fatal("feed check not queued once", len(s.queue))
		}
		if _, ok := s.pop(); ok {
			t.Fatal("feed check started while its podcast is in use")
		}
		s.mediaActive, s.mediaPromotes = "", ""
		job, ok := s.pop()
		if !ok {
			t.Fatal("feed check not started")
		}
		s.runJob(job)
		if _, ok := s.polled[id]; !ok {
			t.Fatal("feed check not recorded")
		}
		s.mediaActive, s.mediaPromotes = "protected-promotion", id
		pass()
		if len(s.queue) != 0 {
			t.Fatal("feed checked again before its interval")
		}
	}
}
