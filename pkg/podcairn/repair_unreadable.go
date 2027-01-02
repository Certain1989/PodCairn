package podcairn

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// A disk that finds no healthy copy of a block refuses to read it. Such a file
// is not missing, and nobody can tell what is left of it, so there is no
// digest to record. A repair that was approved moves it to the private recovery
// folder and then goes on as for a missing file. It never overwrites it, and
// removes it only once exactly the archived bytes are back in its place.
func unreadableName(txn string) string { return txn + ".unreadable" }

// unreadableContent stands for the digest of such a file and equals none.
const unreadableContent = "unreadable"

// diskRefuses reports whether the disk itself fails to read the file. Missing
// permissions or an interrupted look are no such answer.
func diskRefuses(ctx context.Context, f *intentFile) bool {
	if f == nil {
		return false
	}
	buf := make([]byte, 64<<10)
	for at := int64(0); at < f.size && ctx.Err() == nil; {
		n, e := f.data().ReadAt(buf, at)
		if e != nil {
			return e != io.EOF && errors.Is(e, unix.EIO)
		}
		at += int64(n)
	}
	return false
}

// setUnreadableAside moves the file in one step that replaces nothing. Both
// outcomes of an interruption are known states: it is still in its place, or
// the place is empty and the file is complete in the recovery folder.
func setUnreadableAside(ctx context.Context, r *archiveRoots, d *os.File, name, txn string) error {
	f, e := inspectIntentFile(d, name)
	defer f.close()
	if e != nil || !diskRefuses(ctx, f) {
		return errRepairHeld
	}
	current, e := inspectIntentFile(d, name)
	defer current.close()
	if e != nil || !current.matches(f.id) || current.links != 1 || !statStable(f.opened, current.opened) {
		return errRepairHeld
	}
	kept := unreadableName(txn)
	if e = unix.Renameat2(int(d.Fd()), name, int(r.recovery.Fd()), kept, unix.RENAME_NOREPLACE); e != nil {
		return e
	}
	if e = errors.Join(r.recovery.Sync(), d.Sync()); e != nil {
		return e
	}
	moved, e := inspectIntentFile(r.recovery, kept)
	defer moved.close()
	if e != nil || !moved.matches(f.id) {
		return errRepairHeld
	}
	return nil
}

// discardUnreadable removes what setUnreadableAside kept for this repair. The
// caller has just verified that the archived bytes are in their place again.
func discardUnreadable(r *archiveRoots, txn string) error {
	f, e := inspectIntentFile(r.recovery, unreadableName(txn))
	defer f.close()
	if e != nil {
		return e
	}
	if f != nil {
		if f.links != 1 {
			return errRepairHeld
		}
		if e = unix.Unlinkat(int(r.recovery.Fd()), unreadableName(txn), 0); e != nil {
			return e
		}
	}
	return r.recovery.Sync()
}

// keptUnreadable tells the owner about a file that is still set aside.
func keptUnreadable(r *archiveRoots, txn string) string {
	if !validRootBinding(txn) || !pathExistsAt(r.recovery, unreadableName(txn)) {
		return ""
	}
	return "The unreadable file was kept as " + archivePrivate + "/" + archiveRecovery + "/" + unreadableName(txn) + ". Delete it when you no longer need it: until then, a full backup stops at this file."
}
