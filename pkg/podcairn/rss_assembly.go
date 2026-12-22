package podcairn

import (
	"context"
	"sync"
	"time"
)

// Separate the short ordinary feed budget from the bounded large assembly pool.
// A long assembly still holds only its own podcast lock; database cursors are
// released between pages, and the slot is released before response streaming.
const rssLargeEpisodeThreshold = 512
const rssLargeCompanionThreshold = 8192

type rssLongContextKey struct{}

type rssAssembly struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (d *rssDelivery) beginLongAssembly(parent context.Context, podcast string, unlock func()) (context.Context, func(), bool) {
	select {
	case d.longFeeds <- struct{}{}:
	default:
		return parent, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(d.ctx, cancel)
	ctx = context.WithValue(ctx, rssLongContextKey{}, true)
	a := &rssAssembly{cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	if d.stopping || parent.Err() != nil || d.assemblies[podcast] != nil {
		d.mu.Unlock()
		stop()
		cancel()
		<-d.longFeeds
		return parent, nil, false
	}
	d.assemblies[podcast] = a
	d.mu.Unlock()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			stop()
			cancel()
			d.mu.Lock()
			delete(d.assemblies, podcast)
			unlock()
			close(a.done)
			<-d.longFeeds
			d.mu.Unlock()
		})
	}, true
}

func (d *rssDelivery) interruptAssembly(ctx context.Context, podcast string) {
	d.mu.Lock()
	a := d.assemblies[podcast]
	if a != nil {
		a.cancel()
	}
	d.mu.Unlock()
	if a == nil {
		return
	}
	// Do not turn a stuck filesystem operation into a management stall. The
	// ordinary lock admission will return busy if cancellation is not prompt.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-a.done:
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Remember a proven expensive small archive across requests. Eviction only
// loses a performance hint; it never waives a proof or grants access.
func (d *rssDelivery) noteLongFeed(podcast string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.longHints.put(podcast, true)
}
func (d *rssDelivery) prefersLongFeed(podcast string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, _ := d.longHints.get(podcast)
	return v
}

// A complete ordinary response is positive evidence that the old hint is
// no longer needed. Long-path success alone is not evidence of short cost.
func (d *rssDelivery) clearLongFeedHint(podcast string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.longHints.remove(podcast)
}
