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
const maxCompanionProjectionBytes = maxEpisodeBytes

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
	s.reserved = s.size
	need := n - s.size
	amount := max(int64(rssSpoolReservation), need)
	end, e := checkedArchiveBytes(s.size, amount)
	if e != nil {
		amount = need
		end = n
	}
	release, e := reserveSharedDisk(s.dir, amount)
	if e != nil && amount != need {
		amount = need
		end = n
		release, e = reserveSharedDisk(s.dir, amount)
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
	fd, e := unix.Openat(int(s.dir.Fd()), ".", unix.O_TMPFILE|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(fd), "rss-response")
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
			// No named scratch fallback. Keep the existing bounded in-memory
			// capability on filesystems without anonymous temporary files.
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
