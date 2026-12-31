package podcairn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Stat equality is not a content generation: even nanosecond fields can
// repeat on successive writes. Observe ordinary filesystem changes from
// checked directory descriptors, independently of the timestamp comparison.
// This is supplemental evidence under the exclusive-writer archive contract,
// not protection against arbitrary concurrent writers, mmap or storage faults.
// One notification instance and bounded name/directory working sets serve all
// RSS files; no per-file descriptors or kernel watches are retained.
type rssWatchedDir struct {
	id      [2]uint64
	wd      int
	changed bool // the folder itself, so perhaps every name in it
}

type rssWatchedName struct {
	dir  *rssWatchedDir
	name string
}

type rssChangeToken struct {
	name    rssWatchedName
	order   uint64 // a later one has a higher number
	changed bool   // an event named the file, rather than its observation ending
}

type rssChanges struct {
	active bool
	fd     int
	order  uint64 // of the last token
	dirs   rssEvidenceCache[[2]uint64, *rssWatchedDir]
	names  rssEvidenceCache[rssWatchedName, *rssChangeToken]
	byWD   map[int]*rssWatchedDir
}

// All methods run under the delivery mutex. Loss of observation, including
// an overflowing queue or an ambiguous watch identity, loses ALL tokens.
// The next checked open can start fresh; no stale token can be re-admitted.
func (c *rssChanges) reset() {
	if c.active {
		_ = unix.Close(c.fd)
	}
	*c = rssChanges{order: c.order, dirs: rssEvidenceCache[[2]uint64, *rssWatchedDir]{limit: c.dirs.limit}, names: rssEvidenceCache[rssWatchedName, *rssChangeToken]{limit: c.names.limit}}
}

func (c *rssChanges) init() error {
	if c.active {
		return nil
	}
	fd, e := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if e != nil {
		return errInspectionUncertain
	}
	c.fd, c.active, c.byWD = fd, true, make(map[int]*rssWatchedDir)
	return nil
}

// Drain synchronously at evidence boundaries. A bounded amount of work is
// allowed per call; a continuously busy or lost queue invalidates evidence
// instead of letting an unobserved change authorize reuse.
func (c *rssChanges) drain() bool {
	if !c.active {
		return false
	}
	var buf [16 << 10]byte
	for range 4 {
		n, e := unix.Read(c.fd, buf[:])
		if errors.Is(e, unix.EAGAIN) {
			return true
		}
		if errors.Is(e, unix.EINTR) {
			continue
		}
		if e != nil || n <= 0 || !c.events(buf[:n]) {
			c.reset()
			return false
		}
	}
	c.reset()
	return false
}

func (c *rssChanges) events(b []byte) bool {
	for len(b) != 0 {
		if len(b) < unix.SizeofInotifyEvent {
			return false
		}
		wd := int(int32(binary.NativeEndian.Uint32(b)))
		mask := binary.NativeEndian.Uint32(b[4:])
		size := uint64(binary.NativeEndian.Uint32(b[12:]))
		if size > uint64(len(b)-unix.SizeofInotifyEvent) || mask&unix.IN_Q_OVERFLOW != 0 {
			return false
		}
		next := unix.SizeofInotifyEvent + int(size)
		dir := c.byWD[wd]
		if dir == nil {
			return false
		}
		if mask&unix.IN_IGNORED != 0 {
			delete(c.byWD, wd)
			c.dirs.remove(dir.id)
		} else if size == 0 {
			// Self events invalidate every name in this directory. Retain the
			// kernel watch until its explicit removal or IN_IGNORED.
			dir.changed = true
			dir = &rssWatchedDir{id: dir.id, wd: wd}
			c.byWD[wd] = dir
			c.dirs.put(dir.id, dir)
		} else {
			name := b[unix.SizeofInotifyEvent:next]
			end := bytes.IndexByte(name, 0)
			if end <= 0 {
				return false
			}
			key := rssWatchedName{dir, string(name[:end])}
			if token, ok := c.names.get(key); ok {
				token.changed = true
			}
			c.names.remove(key)
		}
		b = b[next:]
	}
	return true
}

func (c *rssChanges) evictDir() {
	if c.dirs.order.Len() == 0 {
		return
	}
	dir := c.dirs.order.Back().Value.(rssEvidenceEntry[[2]uint64, *rssWatchedDir]).value
	// Consume IN_IGNORED before reusing a descriptor number. Any uncertain
	// removal loses the instance, rather than misattributing a late event.
	if _, e := unix.InotifyRmWatch(c.fd, uint32(dir.wd)); e != nil || !c.drain() || c.byWD[dir.wd] != nil {
		c.reset()
	}
}

func (c *rssChanges) observe(dir *os.File, name string) (*rssChangeToken, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	var st unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, errInspectionUncertain
	}
	c.drain()
	if e := c.init(); e != nil {
		return nil, e
	}
	id := [2]uint64{uint64(st.Dev), st.Ino}
	watch, ok := c.dirs.get(id)
	if !ok {
		if len(c.dirs.entries) >= c.dirs.limit {
			c.evictDir()
		}
		if e := c.init(); e != nil {
			return nil, e
		}
		const mask = unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR
		wd, e := unix.InotifyAddWatch(c.fd, anchorDir(dir), mask)
		if errors.Is(e, unix.ENOSPC) && len(c.dirs.entries) != 0 {
			// No operator watch-limit adjustment is needed for eviction. A
			// second failure is uncertain admission, not a metadata fallback.
			c.evictDir()
			if e = c.init(); e != nil {
				return nil, e
			}
			wd, e = unix.InotifyAddWatch(c.fd, anchorDir(dir), mask)
		}
		if e != nil {
			return nil, errInspectionUncertain
		}
		if c.byWD[wd] != nil {
			c.reset()
			return nil, errInspectionUncertain
		}
		watch = &rssWatchedDir{id: id, wd: wd}
		c.byWD[wd] = watch
		c.dirs.put(id, watch)
	}
	key := rssWatchedName{watch, name}
	if token, ok := c.names.get(key); ok {
		return token, nil
	}
	c.order++
	token := &rssChangeToken{name: key, order: c.order}
	c.names.put(key, token)
	return token, nil
}

// forget ends the observation of a name in every folder, as if the file had
// changed.
func (c *rssChanges) forget(name string) {
	for _, e := range c.dirs.entries {
		key := rssWatchedName{e.Value.(rssEvidenceEntry[[2]uint64, *rssWatchedDir]).value, name}
		if token, ok := c.names.get(key); ok {
			token.changed = true
			c.names.remove(key)
		}
	}
}

func (c *rssChanges) valid(token *rssChangeToken) bool {
	if token == nil || !c.drain() || c.byWD[token.name.dir.wd] != token.name.dir {
		return false
	}
	current, ok := c.names.get(token.name)
	return ok && current == token
}

// state tells a file that is as it was from one that is known to have changed or
// moved with its folder. If neither is the case, nobody watched it any more.
func (c *rssChanges) state(token *rssChangeToken) (current, changed bool) {
	current = c.valid(token)
	return current, !current && token != nil && (token.changed || token.name.dir.changed)
}

// foundAt says to which looks at a file a finding applies: to those whose token
// has the number last or a lower one. See rejectLooks.
type foundAt struct {
	last    uint64
	watched bool // the name was watched, so any later token is newer than the finding
}

// found is for a finding about the name while its token was valid.
func (t *rssChangeToken) found() foundAt { return foundAt{t.order, true} }

// fromNow is for a finding from what is read from now on, without a token. So it
// is taken before anything is read.
func (d *rssDelivery) fromNow() foundAt {
	d.mu.Lock()
	defer d.mu.Unlock()
	return foundAt{last: d.changes.order}
}

// unopenedError is why a file with a watched name could not be opened.
type unopenedError struct {
	error
	at foundAt
}

func (e unopenedError) Unwrap() error { return e.error }

func (d *rssDelivery) watchName(dir *os.File, name string) (*rssChangeToken, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil || d.stopping {
		return nil, errInspectionUncertain
	}
	return d.changes.observe(dir, name)
}

// errFileChanged ends a check whose file changed meanwhile. Nothing that was
// found out until then applies to the file that has this name now, not even
// that a check failed. So the whole check starts again from opening the file,
// see startingAgain.
var errFileChanged = errors.New("archive file changed during its check")

// settled is the result e of a check of the open file f, unless the file changed.
// Then no feed goes on using an earlier result, whether or not there is still
// time to check the file again. The result of a later look at it stays.
func (d *rssDelivery) settled(f *intentFile, e error) error {
	return d.settledName(f.change, f.podcast, f.object, e)
}

// settledName is settled for a file that may not have been opened.
func (d *rssDelivery) settledName(change *rssChangeToken, podcast, object string, e error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	current, changed := d.changes.state(change)
	if changed && object != "" {
		d.rejectLooks(podcast, object, change.found())
	}
	if !current {
		return errFileChanged
	}
	return e
}

// startingAgain runs a check that opens its file itself, and once more if the
// file changed meanwhile. If it goes on changing, nobody could look at it.
func startingAgain[T any](check func() (T, error)) (T, error) {
	v, e := check()
	if errors.Is(e, errFileChanged) {
		v, e = check()
	}
	if errors.Is(e, errFileChanged) {
		var none T
		return none, errInspectionUncertain
	}
	return v, e
}

func (d *rssDelivery) currentChange(f *intentFile) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changes.valid(f.change)
}
