package podcairn

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"strings"
)

func protectedFolder(podcast string) string { return "owned-" + podcast }

// Private root is inaccessible to consumer mounts. Directory entries are never
// adopted as episode files; the catalogue claim and existing acquisition
// intent bind each publication to the prepared inode and digest.
func protectedDirectory(ctx context.Context, r *archiveRoots, podcast string, create bool) (*os.File, error) {
	if !validRootBinding(strings.TrimPrefix(podcast, "p-")) {
		return nil, errUnsafePath
	}
	if e := checkPrivate(r.private, true); e != nil {
		return nil, e
	}
	name := protectedFolder(podcast)
	d, e := verificationOpen(r.private, name, unix.O_DIRECTORY)
	if errors.Is(e, unix.ENOENT) && create {
		d, e = mkdirOwned(r.private, name)
	}
	if errors.Is(e, unix.ELOOP) || errors.Is(e, unix.ENOTDIR) || errors.Is(e, unix.EXDEV) {
		return nil, errUnsafePath
	}
	if e != nil {
		return nil, e
	}
	e = checkPrivate(d, true)
	if e == nil {
		if e = checkSameVolume(r.private, d); e != nil {
			nameSeparateVolume(e, archivePrivate+"/"+name)
		}
	}
	if e == nil {
		if e = checkFolderName(ctx, r.private, name); e != nil && !errors.Is(e, errUnsafePath) {
			e = errInspectionUncertain
		}
	}
	if e != nil {
		d.Close()
		return nil, e
	}
	return d, nil
}

// extraFolder is protectedDirectory for reading an extra. If the folder is
// missing or unsafe, the extra is given up for every feed.
func (d *rssDelivery) extraFolder(ctx context.Context, podcast, id string) (*os.File, error) {
	before := d.fromNow()
	dir, e := d.readingFolder(ctx, podcast)
	if errors.Is(e, errAcquisitionHeld) {
		d.mu.Lock()
		d.rejectLooks(podcast, id, before)
		d.mu.Unlock()
	}
	return dir, e
}

// readingFolder does so for a caller that gives up the file itself.
func (d *rssDelivery) readingFolder(ctx context.Context, podcast string) (*os.File, error) {
	dir, e := protectedDirectory(ctx, d.roots, podcast, false)
	switch {
	case e == nil:
		return dir, nil
	case errors.Is(e, unix.ENOENT) || foundUnsafe(e):
		return nil, errors.Join(errAcquisitionHeld, e)
	}
	return nil, errInspectionUncertain
}

func acquisitionDirectory(ctx context.Context, r *archiveRoots, v acquisitionIntent) (*os.File, error) {
	if v.protected {
		return protectedDirectory(ctx, r, v.podcast, false)
	}
	return r.openMediaDirectory(v.folder)
}
