package podcairn

import (
	"sync"
	"testing"
	"time"
)

func TestSlugify(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"The Daily", "the-daily"},
		{"Dan Carlin's Hardcore History", "dan-carlins-hardcore-history"},
		{"WTF with Marc Maron!", "wtf-with-marc-maron"},
		{"  Spaces Everywhere  ", "spaces-everywhere"},
		{"UPPER CASE", "upper-case"},
		{"already-kebab", "already-kebab"},
		{"Episode #42: Special!", "episode-42-special"},
		{"Über Podcast — Great Stuff", "uber-podcast-great-stuff"},
		{"tagesschau in Einfacher Sprache", "tagesschau-in-einfacher-sprache"},
		{"", "podcast"},
		{"---", "podcast"},
		{"A Really Long Title That Exceeds The Maximum Length Allowed For A Slug Because It Just Goes On And On Forever", "a-really-long-title-that-exceeds-the-maximum-length-allowed-for-a-slug-because-i"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := Slugify(tt.input)
			if got != tt.want {
				t.Errorf("Slugify(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCompileSkipPatterns(t *testing.T) {
	patterns := []string{`(?i)best\s+of`, `rebroadcast`, `[invalid`}
	compiled := CompileSkipPatterns(patterns)
	// Should compile 2 valid patterns, skip the invalid one.
	if len(compiled) != 2 {
		t.Fatalf("got %d compiled patterns, want 2", len(compiled))
	}
}

func TestMatchesSkipPattern(t *testing.T) {
	patterns := CompileSkipPatterns([]string{`(?i)best\s+of`, `(?i)rebroadcast`})

	tests := []struct {
		title string
		desc  string
		want  bool
	}{
		{"Regular Episode", "A normal description.", false},
		{"Best Of 2024", "Highlights from the year.", true},
		{"BEST OF December", "Monthly recap.", true},
		{"Episode 10", "This is a rebroadcast of episode 5.", true},
		{"Rebroadcast: Classic Episode", "Original air date 2020.", true},
		{"Episode 42", "No matching content here.", false},
	}

	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			got := MatchesSkipPattern(patterns, tt.title, tt.desc)
			if got != tt.want {
				t.Errorf("MatchesSkipPattern(%q, %q) = %v, want %v", tt.title, tt.desc, got, tt.want)
			}
		})
	}
}

func TestMatchesSkipPatternEmpty(t *testing.T) {
	// No patterns should never match.
	if MatchesSkipPattern(nil, "anything", "at all") {
		t.Error("nil patterns should never match")
	}
}

// waitForPodcastLockCount waits for the lock map to reach want. Handlers can
// leave a detached goroutine holding a lock (handleRefreshPodcast spawns one),
// so asserting the count directly would depend on that goroutine having
// happened to finish rather than on any synchronisation.
func waitForPodcastLockCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := podcastLockCount()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock count = %d, want %d after 2s", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// The lock map must not grow for the life of the process: a podcast that is
// deleted, or simply never touched again, should leave nothing behind.
func TestLockPodcastReleasesItsEntry(t *testing.T) {
	before := podcastLockCount()

	unlock := lockPodcast("transient")
	if got := podcastLockCount(); got != before+1 {
		t.Errorf("lock count while held = %d, want %d", got, before+1)
	}
	unlock()

	if got := podcastLockCount(); got != before {
		t.Errorf("lock count after release = %d, want %d", got, before)
	}
}

func TestLockPodcastExcludesConcurrentHolders(t *testing.T) {
	const goroutines = 8
	const increments = 200

	counter := 0
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range increments {
				unlock := lockPodcast("contended")
				counter++
				unlock()
			}
		})
	}
	wg.Wait()

	if want := goroutines * increments; counter != want {
		t.Errorf("counter = %d, want %d: mutual exclusion was lost", counter, want)
	}
	if got := podcastLockCount(); got != 0 {
		t.Errorf("lock count after contention = %d, want 0", got)
	}
}

// The reference count is what makes removal safe. A naive delete would let one
// goroutine hold an orphaned mutex while the next created a fresh one, so both
// would proceed at once; this drives that interleaving hard.
func TestLockPodcastKeepsExclusionAcrossEntryChurn(t *testing.T) {
	var wg sync.WaitGroup
	inside := 0
	var guard sync.Mutex
	overlaps := 0

	for range 16 {
		wg.Go(func() {
			for range 100 {
				unlock := lockPodcast("churn")

				guard.Lock()
				inside++
				if inside > 1 {
					overlaps++
				}
				guard.Unlock()

				guard.Lock()
				inside--
				guard.Unlock()

				unlock()
			}
		})
	}
	wg.Wait()

	if overlaps != 0 {
		t.Errorf("%d overlapping critical sections: exclusion lost across entry churn", overlaps)
	}
	if got := podcastLockCount(); got != 0 {
		t.Errorf("lock count = %d, want 0 after all holders released", got)
	}
}

// A panicking caller must still release its lock and leave the map consistent,
// or one bad request would wedge that podcast for the life of the process.
func TestLockPodcastReleasesOnPanic(t *testing.T) {
	before := podcastLockCount()

	func() {
		defer func() { _ = recover() }()
		defer lockPodcast("panicky")()
		panic("boom")
	}()

	if got := podcastLockCount(); got != before {
		t.Fatalf("lock count after a panic = %d, want %d", got, before)
	}

	// And the podcast is still lockable.
	unlock := lockPodcast("panicky")
	unlock()
}

// An entry must not be dropped while goroutines are still blocked acquiring it.
func TestLockPodcastKeepsEntryWhileWaitersBlock(t *testing.T) {
	unlock := lockPodcast("blocked")

	var wg sync.WaitGroup
	started := make(chan struct{}, 8)
	for range 8 {
		wg.Go(func() {
			started <- struct{}{}
			lockPodcast("blocked")()
		})
	}
	for range 8 {
		<-started
	}

	if got := podcastLockCount(); got != 1 {
		t.Errorf("lock count with waiters blocked = %d, want 1", got)
	}

	unlock()
	wg.Wait()

	if got := podcastLockCount(); got != 0 {
		t.Errorf("lock count after every waiter released = %d, want 0", got)
	}
}

// Calling the unlock function twice must not release a lock another goroutine
// now holds. sync.Mutex tracks no ownership, so an unguarded second call would
// let a third caller into the critical section alongside the holder.
func TestLockPodcastUnlockIsIdempotent(t *testing.T) {
	unlock := lockPodcast("idempotent")

	held := make(chan struct{})
	releaseHolder := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer lockPodcast("idempotent")()
		close(held)
		<-releaseHolder
	})

	unlock()
	<-held
	// The second goroutine is inside the critical section; a stray second call
	// must not hand its lock to anyone else.
	unlock()

	entered := make(chan struct{})
	go func() {
		defer lockPodcast("idempotent")()
		close(entered)
	}()

	select {
	case <-entered:
		t.Error("a third caller entered while the lock was held")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseHolder)
	wg.Wait()
	<-entered
	waitForPodcastLockCount(t, 0)
}
