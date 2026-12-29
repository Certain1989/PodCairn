package podcairn

import (
	"errors"
	"io"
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
	return unix.Unlinkat(int(dir.Fd()), name, 0)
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
