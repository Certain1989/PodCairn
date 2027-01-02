package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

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

// asideFile tells which unreadable file an approval covers. The journal keeps
// it beside the authority, from the preview to the end: without it, a repair of
// a missing file never touches a file that is there, nor the recovery folder.
// Moving it changes the last of its times, so the journal also gets the new one.
// That is what proves later that nobody has touched the file since.
type asideFile struct {
	inode               uint64
	size, mtime, change int64 // times in nanoseconds
	moved               int64 // as change, after the move
}

const asideMark = " unreadable:"

func (a asideFile) set() bool { return a.inode != 0 }
func (a asideFile) String() string {
	if !a.set() {
		return ""
	}
	s := fmt.Sprintf("%s%d:%d:%d:%d", asideMark, a.inode, a.size, a.mtime, a.change)
	if a.moved != 0 {
		s += fmt.Sprintf(":%d", a.moved)
	}
	return s
}

// splitAside separates it from the recorded authority. What it can't read
// stays there, so that no authority matches it.
func splitAside(recorded string) (string, asideFile) {
	authority, rest, found := strings.Cut(recorded, asideMark)
	var a asideFile
	if !found {
		return recorded, a
	}
	format, fields := "%d:%d:%d:%d", []any{&a.inode, &a.size, &a.mtime, &a.change}
	if strings.Count(rest, ":") == len(fields) {
		format, fields = format+":%d", append(fields, &a.moved)
	}
	if _, e := fmt.Sscanf(rest, format, fields...); e != nil || a.String() != asideMark+rest {
		return recorded, asideFile{}
	}
	return authority, a
}

func asideOf(f *intentFile) asideFile {
	return asideFile{inode: f.opened.Ino, size: f.opened.Size, mtime: f.opened.Mtim.Nano(), change: f.opened.Ctim.Nano()}
}

// inPlace reports whether f is this file, unchanged since it was looked at.
func (a asideFile) inPlace(f *intentFile) bool {
	a.moved = 0
	return a.set() && f != nil && f.links == 1 && asideOf(f) == a
}

// isKept reports whether f is this file after its move. Between the move and
// the record of it nothing tells whether the file was changed meanwhile. Then
// this compares what it can, and discard leaves the file alone.
func (a asideFile) isKept(f *intentFile) bool {
	if f == nil || !a.set() || f.links != 1 {
		return false
	}
	now := asideOf(f)
	if a.moved != 0 && now.change != a.moved {
		return false
	}
	now.change, now.moved = a.change, a.moved
	return now == a
}

// kept reports whether the file lies in the recovery folder. Anything else of
// that name is an error. A repair that set nothing aside doesn't look there.
func (a asideFile) kept(r *archiveRoots, txn string) (bool, error) {
	if !a.set() {
		return false, nil
	}
	f, e := inspectIntentFile(r.recovery, unreadableName(txn))
	defer f.close()
	if e != nil || f == nil {
		return false, e
	}
	if !a.isKept(f) {
		return false, errRepairHeld
	}
	return true, nil
}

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
			return e != io.EOF && errors.Is(e, unix.EIO) && ctx.Err() == nil
		}
		at += int64(n)
	}
	return false
}

// setAside moves exactly this file in one step that replaces nothing. After an
// interruption it is either still in its place or complete in the recovery
// folder. syncAside makes the second lasting, also when a later start goes on.
// The caller records what a holds then.
func (a *asideFile) setAside(ctx context.Context, r *archiveRoots, d *os.File, name, txn string) error {
	f, e := inspectIntentFile(d, name)
	defer f.close()
	if e != nil || !a.inPlace(f) || !diskRefuses(ctx, f) {
		return errRepairHeld
	}
	current, e := inspectIntentFile(d, name)
	defer current.close()
	if e != nil || !a.inPlace(current) || ctx.Err() != nil {
		return errRepairHeld
	}
	if unix.Renameat2(int(d.Fd()), name, int(r.recovery.Fd()), unreadableName(txn), unix.RENAME_NOREPLACE) != nil {
		return errRepairHeld
	}
	moved, e := inspectIntentFile(r.recovery, unreadableName(txn))
	defer moved.close()
	a.moved = 0
	if e != nil || !a.isKept(moved) {
		return errRepairHeld
	}
	a.moved = moved.opened.Ctim.Nano()
	return nil
}

// syncAside proves that the file is kept, and keeps it there.
func (a asideFile) syncAside(r *archiveRoots, d *os.File, txn string, fault acquisitionFault) error {
	if !a.set() {
		return nil
	}
	if r.recovery.Sync() != nil {
		return errRepairHeld
	}
	if e := tripAcquisition(fault, "after-aside-recovery-sync"); e != nil {
		return e
	}
	if d.Sync() != nil {
		return errRepairHeld
	}
	if kept, e := a.kept(r, txn); e != nil || !kept {
		return errRepairHeld
	}
	return nil
}

// settle does so for a repair that is given up, if the file was moved.
func (a asideFile) settle(r *archiveRoots, d *os.File, txn string, fault acquisitionFault) error {
	if kept, e := a.kept(r, txn); e != nil {
		return errRepairHeld
	} else if !kept {
		return nil
	}
	return a.syncAside(r, d, txn, fault)
}

// discard removes the file that was set aside, and nothing else. The caller has
// just verified that the archived bytes are in their place again. Without the
// record of the move the file stays.
func (a asideFile) discard(r *archiveRoots, txn string) error {
	if a.moved == 0 {
		return nil
	}
	f, e := inspectIntentFile(r.recovery, unreadableName(txn))
	defer f.close()
	if e != nil {
		return e
	}
	if f != nil {
		if !a.isKept(f) {
			return errRepairHeld
		}
		if e = unix.Unlinkat(int(r.recovery.Fd()), unreadableName(txn), 0); e != nil {
			return e
		}
	}
	return r.recovery.Sync()
}

func asidePath(txn string) string {
	return archivePrivate + "/" + archiveRecovery + "/" + unreadableName(txn)
}

// note tells the owner about the file if it is still set aside.
func (a asideFile) note(r *archiveRoots, txn string) string {
	if kept, e := a.kept(r, txn); e != nil || !kept {
		return ""
	}
	return "The file that was set aside is kept as " + asidePath(txn) + ". Delete it when you no longer need it. While the disk can’t read it, a full backup stops at this file."
}

// logKept does so in the log, for a repair that ends without an owner waiting.
func (a asideFile) logKept(r *archiveRoots, txn string) {
	if a.note(r, txn) != "" {
		slog.Warn("a file that a repair set aside was kept", "path", asidePath(txn), "action", "delete it when you no longer need it; while the disk can’t read it, a full backup stops at it")
	}
}

// approvedAside is what an open repair covers. It is only good for a message.
func approvedAside(ctx context.Context, c *catalogue, txn string) asideFile {
	v, e := loadRepair(ctx, c, txn)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return asideFile{}
	}
	return v.aside
}
