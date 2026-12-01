package podcairn

import (
	"context"
	"sync"
	"time"
)

// Separate the short ordinary feed budget from a single large assembly slot.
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
	if d.stopping || parent.Err() != nil {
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
