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
	if !ownedPrivateDir(r.private) || !validRootBinding(strings.TrimPrefix(podcast, "p-")) {
		return nil, errUnsafePath
	}
	name := protectedFolder(podcast)
	d, e := verificationOpen(r.private, name, unix.O_DIRECTORY)
	if errors.Is(e, unix.ENOENT) && create {
		d, e = mkdirOwned(r.private, name)
	}
	if e != nil {
		return nil, e
	}
	if !ownedPrivateDir(d) || checkFolderName(ctx, r.private, name) != nil {
		d.Close()
		return nil, errUnsafePath
	}
	return d, nil
}
func acquisitionDirectory(ctx context.Context, r *archiveRoots, v acquisitionIntent) (*os.File, error) {
	if v.protected {
		return protectedDirectory(ctx, r, v.podcast, false)
	}
	return r.openMediaDirectory(v.folder)
}
