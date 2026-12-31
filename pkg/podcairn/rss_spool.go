package podcairn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// A complete response is staged before any success status or XML bytes leave
// the server. Small feeds stay in memory; larger feeds spill into an anonymous
// private file, never into the owned media inventory or a persistent cache.
// A killed process leaves no name to reconcile. Reserve only the next
// increment: prior writes already consume filesystem blocks.
const rssSpoolMemory = 1 << 20
const rssSpoolReservation = 4 << 20
const maxRSSOutputBytes = 64 << 20 // fallback if anonymous staging is unavailable
// A single projected companion remains individually bounded.
const maxCompanionProjectionBytes = 2 << 30

type rssSpool struct {
	ctx            context.Context
	dir            *os.File
	mem            bytes.Buffer
	file           *os.File
	size, reserved int64
	release        func()
	noSpill        bool
}

func (s *rssSpool) reserve(n int64) error {
	if n <= s.reserved {
		return nil
	}
	if s.release != nil {
		s.release()
		s.release = nil
	}
	var written int64 // what is still in memory takes no space yet
	if s.file != nil {
		written = s.size
	}
	s.reserved = written
	need := n - written
	amount := max(int64(rssSpoolReservation), need)
	end, e := checkedArchiveBytes(written, amount)
	if e != nil {
		amount = need
		end = n
	}
	release, e := reserveEssentialDisk(s.dir, amount)
	if e != nil && amount != need {
		amount = need
		end = n
		release, e = reserveEssentialDisk(s.dir, amount)
	}
	if e != nil {
		return e
	}
	s.reserved = end
	s.release = release
	return nil
}

func (s *rssSpool) spill(n int64) error {
	if !ownedPrivateDir(s.dir) {
		return errUnsafePath
	}
	if e := s.reserve(n); e != nil {
		return e
	}
	f, e := openAnonymousFile(s.dir)
	if e != nil {
		return e
	}
	if _, e = f.Write(s.mem.Bytes()); e != nil {
		_ = f.Close()
		return e
	}
	s.file = f
	s.mem = bytes.Buffer{}
	return nil
}

func (s *rssSpool) Write(p []byte) (int, error) {
	if e := s.ctx.Err(); e != nil {
		return 0, e
	}
	next, err := checkedArchiveBytes(s.size, int64(len(p)))
	if err != nil {
		return 0, err
	}
	if s.file == nil && !s.noSpill && next > rssSpoolMemory {
		if e := s.spill(next); e != nil {
			if !errors.Is(e, unix.EOPNOTSUPP) && !errors.Is(e, unix.EINVAL) && !errors.Is(e, unix.ENOSYS) {
				return 0, e
			}
			// Neither anonymous nor unlink-on-open staging is supported.
			// Keep the bounded memory-only fallback.
			s.releaseReservations()
			s.noSpill = true
		}
	}
	var n int
	var e error
	if s.file != nil {
		if e = s.reserve(next); e != nil {
			return 0, e
		}
		n, e = s.file.Write(p)
	} else {
		if next > maxRSSOutputBytes {
			return 0, errBudget
		}
		n, e = s.mem.Write(p)
	}
	s.size += int64(n)
	if e == nil && n != len(p) {
		e = io.ErrShortWrite
	}
	return n, e
}

func (s *rssSpool) reader() (io.ReadSeeker, error) {
	if s.file == nil {
		return bytes.NewReader(s.mem.Bytes()), nil
	}
	st, e := s.file.Stat()
	if e != nil {
		return nil, e
	}
	if st.Size() != s.size {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NewSectionReader(s.file, 0, s.size), nil
}

func (s *rssSpool) releaseReservations() {
	if s.release != nil {
		s.release()
		s.release = nil
	}
	s.reserved = 0
}
func (s *rssSpool) close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.releaseReservations()
}

// Some otherwise suitable Linux filesystems lack O_TMPFILE. Create a fresh
// exclusive empty inode in the anchored private directory, verify its
// identity and unlink it before admitting even one private response byte.
// A crash before unlink can leave an empty unknown entry, never a response;
// it is not automatically adopted or removed on a later invocation.
func openUnlinkedSpool(dir *os.File) (*os.File, error) {
	if !ownedPrivateDir(dir) {
		return nil, errUnsafePath
	}
	id, e := rssRandom(16)
	if e != nil {
		return nil, e
	}
	name := "podcairn-spool-" + id
	dfd := int(dir.Fd())
	fd, e := unix.Openat(dfd, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), "rss-response")
	var before, named, after unix.Stat_t
	if !privateRegular(f) || unix.Fstat(fd, &before) != nil || before.Size != 0 || unix.Fstatat(dfd, name, &named, unix.AT_SYMLINK_NOFOLLOW) != nil || before.Dev != named.Dev || before.Ino != named.Ino || named.Nlink != 1 || named.Size != 0 {
		f.Close()
		return nil, errUnsafePath
	}
	e = removeExactly(dir, name, f)
	if errors.Is(e, errDriveUnsupported) {
		// Without this, large feeds could not be sent from such a drive. The file
		// was made a moment ago under a random name, and is compared above.
		e = unix.Unlinkat(dfd, name, 0)
	}
	if e != nil {
		f.Close()
		return nil, e
	}
	if unix.Fstat(fd, &after) != nil || after.Dev != before.Dev || after.Ino != before.Ino || after.Nlink != 0 || after.Size != 0 || after.Mode != before.Mode || after.Uid != before.Uid {
		f.Close()
		return nil, errUnsafePath
	}
	return f, nil
}
