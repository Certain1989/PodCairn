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

var renameExclusively = unix.Renameat2 // tests replace it

// errDriveUnsupported: some network and FUSE drives can't give a file another
// name without the risk of replacing one that has that name already.
var errDriveUnsupported = errors.New("the drive lacks a file operation that is needed")

// giveName renames an entry of this folder unless the new name is taken.
func giveName(dir *os.File, from, to string) error {
	fd := int(dir.Fd())
	e := renameExclusively(fd, from, fd, to, unix.RENAME_NOREPLACE)
	if errors.Is(e, unix.EINVAL) || errors.Is(e, unix.ENOSYS) || errors.Is(e, unix.EOPNOTSUPP) {
		return errors.Join(errDriveUnsupported, e)
	}
	return e
}

// keptEntry says that an entry was not removed and has another name now.
type keptEntry struct {
	name  string
	cause error
}

func (k *keptEntry) Error() string { return "an entry was not removed and has another name now" }
func (k *keptEntry) Unwrap() error { return k.cause }

// presentName is the name of an entry after its removal failed.
func presentName(name string, e error) string {
	var k *keptEntry
	if errors.As(e, &k) {
		return k.name
	}
	return name
}

// removeExactly removes this file or empty folder. Anything else that has its
// name stays untouched. The system can only remove by name, so the entry first
// gets one that nobody else knows, and is compared again there. Where that is
// not possible, it stays. Only this user and root can change names in a folder
// where this is allowed.
func removeExactly(dir *os.File, name string, made *os.File) error {
	flags := 0
	if !ownedPrivateDir(dir) || !isExactly(dir, name, made, &flags) {
		return errUnsafePath
	}
	aside, e := randomName("removing-")
	if e != nil {
		return e
	}
	if e = giveName(dir, name, aside); e != nil {
		return e
	}
	ours := isExactly(dir, aside, made, &flags)
	if e = errUnsafePath; ours {
		if e = unix.Unlinkat(int(dir.Fd()), aside, flags); e == nil {
			return nil
		}
	}
	// It is still there, such as a folder that is not empty.
	if back := giveName(dir, aside, name); back != nil {
		slog.Warn("a file or folder has another name now", "name", name, "present", aside, "from PodCairn", ours)
		return &keptEntry{aside, errors.Join(e, back)}
	}
	return e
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

// keptOutput says which file stays although its output failed.
type keptOutput struct{ name, state string }

const (
	outputEmpty      = "it is empty"
	outputIncomplete = "it is incomplete"
	outputUncertain  = "it is complete, but may not outlast a power failure"
)

func (k keptOutput) Error() string { return k.name + " stays; " + k.state }

// partialOutput writes under another name first, so that a file with this name
// is always complete. A drive that can't do that is refused before anything is
// written to it. The empty file that has shown this then stays, because it can't
// be removed safely there; it has always the same name.
func partialOutput(dir *os.File, name string, write func(io.Writer) error) (result error) {
	first, partial := name+".check", name+".partial"
	if !visibleComponent(first) || !visibleComponent(partial) || pathExistsAt(dir, name) || pathExistsAt(dir, partial) {
		return errOccupied
	}
	flags, mode, found := unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, uint64(0600), pathExistsAt(dir, first)
	if found { // an earlier try left it
		flags, mode = unix.O_WRONLY, 0
	}
	f, e := openRegularAt(dir, first, flags, mode)
	if e != nil {
		return e
	}
	defer f.Close()
	if st, e := f.Stat(); e != nil || !privateRegular(f) || st.Size() != 0 {
		return errOccupied
	}
	if e = giveName(dir, first, partial); e != nil {
		return errors.Join(e, keptOutput{first, outputEmpty})
	}
	defer func() {
		if result != nil {
			e := errUnsafePath // it is not from this attempt
			if !found {
				e = removeExactly(dir, partial, f)
			}
			if e != nil && pathExistsAt(dir, presentName(partial, e)) {
				slog.Warn("an incomplete file was not removed", "file", presentName(partial, e))
				result = errors.Join(result, keptOutput{presentName(partial, e), outputIncomplete})
			}
			result = errors.Join(result, dir.Sync())
		}
	}()
	if e = errors.Join(write(f), f.Sync()); e != nil {
		return e
	}
	if !isExactly(dir, partial, f, new(int)) {
		return errUnsafePath
	}
	if e = giveName(dir, partial, name); e != nil {
		return e
	}
	if !isExactly(dir, name, f, new(int)) {
		if e = giveName(dir, name, partial); e != nil {
			slog.Warn("a file that PodCairn did not write has the name of its output", "file", name)
		}
		return errUnsafePath
	}
	return syncOutput(dir, name)
}

func syncOutput(dir *os.File, name string) error {
	if e := syncFolder(dir); e != nil {
		return errors.Join(e, keptOutput{name, outputUncertain})
	}
	return nil
}

var syncFolder = (*os.File).Sync // tests replace it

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
