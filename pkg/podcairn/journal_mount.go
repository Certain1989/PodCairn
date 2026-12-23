package podcairn

import (
	"context"
	"database/sql"
	"log/slog"
	"strconv"

	"golang.org/x/sys/unix"
)

// Journals name directories and files by mount, device and inode. The kernel
// assigns the mount number anew for every container, and the device number of
// some filesystems (Btrfs, ZFS, NFS) on every mount, so both only identify a
// file within one process run. Only the inode is a property of the archive.
//
// Rows of a restored copy are left out: their identities belong to other
// files, and only an operator's review may bind them again.
const (
	intentsLive   = `held_reason IS NOT 'restored-identity-unverified'`
	deletionsLive = `podcast_id IN (SELECT podcast_id FROM deletion_intents WHERE held_reason IS NOT 'restored-identity-unverified')`
)

var journalIdentities = []struct{ table, prefix, live string }{
	{"intents", "stage", intentsLive},
	{"intents", "raw", intentsLive},
	{"intents", "final", intentsLive},
	{"intents", "old", intentsLive},
	{"intents", "target_dir", intentsLive},
	{"artwork_intents", "folder", "restored=0"},
	{"artwork_intents", "stage", "restored=0"},
	{"protected_promotions", "private", "restored=0"},
	{"protected_promotions", "public", "restored=0"},
	{"protected_promotions", "file", "restored=0"},
	{"companion_file_intents", "dir", "restored=0"},
	{"companion_file_intents", "stage", "restored=0"},
	{"companion_file_repairs", "dir", "restored=0"},
	{"companion_file_repairs", "stage", "restored=0"},
	{"companion_file_repairs", "old", "restored=0"},
	{"deletion_intents", "folder", deletionsLive},
	{"deletion_files", "file", deletionsLive},
	{"protected_deletion_dirs", "folder", deletionsLive},
}

// rebindJournals carries unfinished work over to the mount of this run. The
// caller holds both writer locks on roots whose archive binding was proven,
// and no other work has started. It authorizes nothing: every step still
// compares the inode and, where recorded, size and digest before it acts.
func rebindJournals(ctx context.Context, r *archiveRoots) error {
	number, e := mountIdentity(r.media)
	if e != nil {
		return e
	}
	var st unix.Stat_t
	if unix.Fstat(int(r.media.Fd()), &st) != nil {
		return errUnsafePath
	}
	mount, device := strconv.FormatUint(number, 10), strconv.FormatUint(uint64(st.Dev), 10)
	var changed int64
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, j := range journalIdentities {
			result, e := tx.ExecContext(ctx, `UPDATE `+j.table+` SET `+j.prefix+`_mount=?1,`+j.prefix+`_device=?2 WHERE `+j.prefix+`_inode IS NOT NULL AND (`+j.prefix+`_mount!=?1 OR `+j.prefix+`_device!=?2) AND `+j.live, mount, device)
			if e != nil {
				return e
			}
			n, e := result.RowsAffected()
			if e != nil {
				return e
			}
			changed += n
		}
		return nil
	})
	if e == nil && changed > 0 {
		slog.Info("unfinished work continues on a new mount", "records", changed)
	}
	return e
}
