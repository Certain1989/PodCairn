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
// A killed process leaves no name to reconcile. The staged size uses the
// existing single-object archive bound and shared device reservation ledger.
const rssSpoolMemory = 1 << 20
const rssSpoolReservation = 4 << 20
const maxRSSOutputBytes = 64 << 20 // fallback if anonymous staging is unavailable
const maxRSSStagedBytes = maxEpisodeBytes

type rssSpool struct {
	ctx            context.Context
	dir            *os.File
	mem            bytes.Buffer
	file           *os.File
	size, reserved int64
	releases       []func()
	noSpill        bool
}

func (s *rssSpool) reserve(n int64) error {
	if n <= s.reserved {
		return nil
	}
	amount := min(int64(maxRSSStagedBytes)-s.reserved, max(int64(rssSpoolReservation), n-s.reserved))
	release, e := reserveSharedDisk(s.dir, amount)
	if e != nil {
		return e
	}
	s.reserved += amount
	s.releases = append(s.releases, release)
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
	if int64(len(p)) > int64(maxRSSStagedBytes)-s.size {
		return 0, errBudget
	}
	next := s.size + int64(len(p))
	if s.file == nil && !s.noSpill && next > rssSpoolMemory {
		if e := s.spill(next); e != nil {
			if errors.Is(e, errUnsafePath) {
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
	for _, release := range s.releases {
		release()
	}
	s.releases = nil
	s.reserved = 0
}
func (s *rssSpool) close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.releaseReservations()
}
