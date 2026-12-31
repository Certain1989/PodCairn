package podcairn

import (
	"fmt"
	"sync"
	"time"
)

// leftOutFiles are those that a scheduled verification passed over because
// nobody could look at them. The verification stays marked as incomplete until
// their turn comes round again, however many other files are good meanwhile.
type leftOutFiles struct {
	mu    sync.Mutex
	known bool
	sweep int
	// The sweep that passed over it last. All of them are files of the archive,
	// so there is no other limit. The one without a name is the mark of an
	// earlier run.
	files map[verificationKey]int
	// Those whose podcast was in use. They are looked at as soon as it is free,
	// and not only in the next sweep.
	later map[verificationKey]laterFile
}

type laterFile struct {
	podcast string
	size    int64 // that the pass has paid for
	larger  bool  // so it waits for the pass that comes to it next
	sweep   int
}

// errPodcastInUse says nothing about the catalogue or about other podcasts.
var errPodcastInUse = fmt.Errorf("%w: the podcast is in use", errWriterBusy)

type verificationKey struct {
	class int
	id    string
}

const maxRecheckPauses = 4096

func (c verificationScheduleCursor) key() verificationKey {
	if c.class == verificationClassCover {
		return verificationKey{c.class, c.podcast}
	}
	return verificationKey{c.class, c.id}
}

// settled reports whether a new sweep begins with nothing left out: neither did
// the last one leave out a file, nor is there one that had no turn in it.
func (l *leftOutFiles) settled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, last := range l.files {
		if last >= l.sweep {
			return false
		}
	}
	return true
}

// begin takes over the mark of an earlier run. Which files it was about is not
// recorded, so it ends with the next sweep, in which every file has its turn. It
// can't wait for the end of that sweep: with frequent restarts it might never end.
func (l *leftOutFiles) begin(failed, newSweep bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.files == nil {
		l.files = map[verificationKey]int{}
	}
	if !l.known && failed {
		l.files[verificationKey{}] = l.sweep - 1
	}
	l.known = true
	if newSweep {
		l.sweep++
		for key, file := range l.later {
			if file.larger && file.sweep < l.sweep-1 { // not there any more
				delete(l.later, key)
			}
		}
		for key, last := range l.files {
			if last < l.sweep-1 { // not there any more
				delete(l.files, key)
			}
		}
	}
}

func (l *leftOutFiles) pass(key verificationKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.later, key)
	if l.files != nil {
		l.files[key] = l.sweep
	}
}

func (l *leftOutFiles) checked(key verificationKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.files, key)
	delete(l.later, key)
}

// inUse passes over a file whose podcast is in use. That alone marks nothing as
// incomplete, but a mark that the file has already stays.
func (l *leftOutFiles) inUse(key verificationKey, file laterFile) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, left := l.files[key]; left {
		l.files[key] = l.sweep
	}
	if l.later == nil {
		l.later = map[verificationKey]laterFile{}
	}
	file.sweep = l.sweep
	l.later[key] = file
}

// next returns one of the files that wait for their podcast. One whose check
// ended without a result that could be saved has a pause first.
func (l *leftOutFiles) next(without map[string]bool, pauses *recheckPauses) (key verificationKey, file laterFile, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, file = range l.later {
		if !file.larger && !without[file.podcast] && !pauses.waits(key, time.Now()) {
			return key, file, true
		}
	}
	return verificationKey{}, laterFile{}, false
}

// waits reports whether a file has its turn there, and nowhere else.
func (l *leftOutFiles) waits(key verificationKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.later[key]
	return ok
}

// tooLarge leaves a file to the pass that comes to it next.
func (l *leftOutFiles) tooLarge(key verificationKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if file, ok := l.later[key]; ok {
		file.larger = true
		l.later[key] = file
	}
}

// waited ends the wait of such a file, whatever came of it.
func (l *leftOutFiles) waited(key verificationKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.later, key)
}

// others reports whether other files are left out, and whether this one was.
func (l *leftOutFiles) others(key verificationKey) (others, this bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, this = l.files[key]
	n := len(l.files)
	if this {
		n--
	}
	return n > 0, this
}

// recheckPauses keep a file whose check ended without a result from being read
// again in every round. Other files don't wait for it.
type recheckPauses struct {
	mu    sync.Mutex
	files map[verificationKey]recheckPause
}

type recheckPause struct {
	last  time.Duration
	until time.Time
}

func (p *recheckPauses) waits(key verificationKey, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.files[key]
	return ok && now.Before(v.until) && v.until.Sub(now) <= unreadRecheck
}

func (p *recheckPauses) add(key verificationKey, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil {
		p.files = map[verificationKey]recheckPause{}
	}
	if _, ok := p.files[key]; !ok && len(p.files) >= maxRecheckPauses {
		// Only the one that is due first loses its pause.
		var first verificationKey
		var until time.Time
		for k, v := range p.files {
			if until.IsZero() || v.until.Before(until) {
				first, until = k, v.until
			}
		}
		delete(p.files, first)
	}
	last := min(max(2*p.files[key].last, catchUpInterval), unreadRecheck)
	p.files[key] = recheckPause{last, now.Add(last)}
}

func (p *recheckPauses) end(key verificationKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.files, key)
}
