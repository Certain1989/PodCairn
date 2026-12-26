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
	id [2]uint64
	wd int
}

type rssWatchedName struct {
	dir  *rssWatchedDir
	name string
}

type rssChangeToken struct {
	name    rssWatchedName
	changed bool // an event named the file, rather than its observation ending
}

type rssChanges struct {
	active bool
	fd     int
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
	*c = rssChanges{dirs: rssEvidenceCache[[2]uint64, *rssWatchedDir]{limit: c.dirs.limit}, names: rssEvidenceCache[rssWatchedName, *rssChangeToken]{limit: c.names.limit}}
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
		watch = &rssWatchedDir{id, wd}
		c.byWD[wd] = watch
		c.dirs.put(id, watch)
	}
	key := rssWatchedName{watch, name}
	if token, ok := c.names.get(key); ok {
		return token, nil
	}
	token := &rssChangeToken{name: key}
	c.names.put(key, token)
	return token, nil
}

func (c *rssChanges) valid(token *rssChangeToken) bool {
	if token == nil || !c.drain() || c.byWD[token.name.dir.wd] != token.name.dir {
		return false
	}
	current, ok := c.names.get(token.name)
	return ok && current == token
}

func (d *rssDelivery) watchName(dir *os.File, name string) (*rssChangeToken, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil || d.stopping {
		return nil, errInspectionUncertain
	}
	return d.changes.observe(dir, name)
}

func (d *rssDelivery) currentChange(f *intentFile) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changes.valid(f.change)
}
