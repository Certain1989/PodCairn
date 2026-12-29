package podcairn

import (
	"errors"
	"io"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"
)

// createdFiles holds the files that one attempt has made itself. They stay
// open, so that no later file can have the same identity. Cleaning up removes
// these and nothing else: a name alone says nothing about who made a file.
type createdFiles map[string]*os.File

func (c createdFiles) add(name string, f *os.File) error {
	fd, e := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if e != nil {
		return e
	}
	c[name] = os.NewFile(uintptr(fd), name)
	return nil
}

func (c createdFiles) close() {
	for _, f := range c {
		_ = f.Close()
	}
}

func (c createdFiles) owns(dir *os.File, name string) bool {
	made := c[name]
	if made == nil {
		return false
	}
	current, e := openRegularAt(dir, name, unix.O_RDONLY, 0)
	if e != nil {
		return false
	}
	defer current.Close()
	return sameProbeObject(current, made)
}

// exactly reports whether the folder holds these files and no others.
func (c createdFiles) exactly(dir *os.File) bool {
	d, e := openArchiveDir(anchorDir(dir))
	if e != nil {
		return false
	}
	defer d.Close()
	entries, e := d.ReadDir(len(c) + 1)
	if e != nil && e != io.EOF || len(entries) != len(c) {
		return false
	}
	for name := range c {
		if !c.owns(dir, name) {
			return false
		}
	}
	return true
}

func (c createdFiles) remove(dir *os.File, name string) error {
	if !c.owns(dir, name) {
		return errUnsafePath
	}
	return removeExactly(dir, name, c[name])
}

var renameAside = unix.Renameat2 // tests replace it

// removeExactly removes this file or empty folder and nothing that has taken its
// name meanwhile. The system can only remove by name, so the entry first gets one
// that nobody else knows. What turns out to be something else gets its name back.
func removeExactly(dir *os.File, name string, made *os.File) error {
	aside, e := randomName("removing-")
	if e != nil {
		return e
	}
	fd, flags := int(dir.Fd()), 0
	e = renameAside(fd, name, fd, aside, unix.RENAME_NOREPLACE)
	if errors.Is(e, unix.EINVAL) || errors.Is(e, unix.ENOSYS) || errors.Is(e, unix.EOPNOTSUPP) {
		// This filesystem can't rename like that, so there is only the look before.
		if !isExactly(dir, name, made, &flags) {
			return errUnsafePath
		}
		return unix.Unlinkat(fd, name, flags)
	}
	if e != nil {
		return e
	}
	if isExactly(dir, aside, made, &flags) {
		if e = unix.Unlinkat(fd, aside, flags); e == nil {
			return nil
		}
		// It is still there, such as a folder that is not empty.
		return errors.Join(e, unix.Renameat2(fd, aside, fd, name, unix.RENAME_NOREPLACE))
	}
	if e = unix.Renameat2(fd, aside, fd, name, unix.RENAME_NOREPLACE); e != nil {
		slog.Warn("a file that PodCairn did not write has another name now", "file", aside)
	}
	return errUnsafePath
}

// isExactly also says how the entry is removed.
func isExactly(dir *os.File, name string, made *os.File, remove *int) bool {
	var a, b unix.Stat_t
	if unix.Fstat(int(made.Fd()), &a) != nil || unix.Fstatat(int(dir.Fd()), name, &b, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	if a.Mode&unix.S_IFMT == unix.S_IFDIR {
		*remove = unix.AT_REMOVEDIR
	}
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode&unix.S_IFMT == b.Mode&unix.S_IFMT
}

// output is privateOutput for a file that this attempt may have to remove.
func (c createdFiles) output(dir *os.File, name string, write func(io.Writer) error) error {
	return privateOutput(dir, name, func(w io.Writer) error {
		f, ok := w.(*os.File)
		if !ok {
			return errors.New("not a file")
		}
		if e := c.add(name, f); e != nil {
			return e
		}
		return write(w)
	})
}
