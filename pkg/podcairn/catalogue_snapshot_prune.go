package podcairn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const maxSnapshotRetention = 3650

var errSnapshotPrune = errors.New("catalogue snapshot retention incomplete; unverified entries preserved")

// Read one bounded batch at a time, independently of the directory's total
// size. Foreign names are never interpreted as an authorization to delete.
func (s *snapshotStore) scan(ctx context.Context, visit func(string) error) error {
	d, e := openArchiveDir(anchorDir(s.dir))
	if e != nil {
		return e
	}
	defer d.Close()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		entries, e := d.ReadDir(64)
		for _, v := range entries {
			if ve := visit(v.Name()); ve != nil {
				return ve
			}
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}

func newerSnapshot(a, b snapshotManifest) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.SnapshotID > b.SnapshotID
}

// Prune only after a new successful publication; always keep that copy even
// if the wall clock moved backwards. Determine the remaining newest copies
// using verified manifests and contents, not filenames or timestamps alone. Memory
// scales with configured retention, not with foreign/unmanaged directory size.
func (s *snapshotStore) prune(ctx context.Context, newest snapshotManifest, keep int, fault acquisitionFault) error {
	if keep == 0 {
		return nil
	}
	if keep < 0 || keep > maxSnapshotRetention {
		return errSnapshotPrune
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotDuration)
	defer cancel()
	if e := s.check(); e != nil {
		return e
	}
	current, e := s.read(ctx, newest.name())
	if e != nil || current != newest {
		return errSnapshotPrune
	}
	// The publication must be independently durable before it can authorize
	// any removal. This is also safe after an interrupted prior invocation.
	if e = s.dir.Sync(); e != nil {
		return e
	}
	survivors := make([]snapshotManifest, 0, keep-1)
	unfinished, unverified := 0, 0
	var left []string // with a name that PodCairn gives
	if e = s.scan(ctx, func(name string) error {
		if strings.HasPrefix(name, "pending-") || strings.HasPrefix(name, "pruning-") ||
			strings.HasPrefix(name, ".pending-") || strings.HasPrefix(name, ".pruning-") || strings.HasPrefix(name, "removing-") {
			unfinished++
			if len(left) < 16 && (name == firstStageName || validRootBinding(name[strings.IndexByte(name, '-')+1:])) {
				left = append(left, name)
			}
			return nil
		}
		if !snapshotCandidateName(name) || name == newest.name() {
			return nil
		}
		m, e := s.read(ctx, name)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e != nil {
			unverified++
			return nil
		}
		if keep == 1 {
			return nil
		}
		if len(survivors) == keep-1 && !newerSnapshot(m, survivors[len(survivors)-1]) {
			return nil
		}
		survivors = append(survivors, m)
		sort.Slice(survivors, func(i, j int) bool { return newerSnapshot(survivors[i], survivors[j]) })
		if len(survivors) > keep-1 {
			survivors = survivors[:keep-1]
		}
		return nil
	}); e != nil {
		return e
	}
	retain := map[string]bool{newest.name(): true}
	for _, m := range survivors {
		retain[m.name()] = true
	}
	// Never mutate the directory while consuming its enumeration. Collect a
	// bounded batch of verified victims and rescan after each batch.
	batchFull := errors.New("snapshot retention batch full")
	var failed error
	interrupted := false // fault hooks model a killed process
	if inject := fault; inject != nil {
		fault = func(step string) error {
			e := inject(step)
			interrupted = interrupted || e != nil
			return e
		}
	}
	for {
		victims, changed := make([]snapshotManifest, 0, 64), 0
		e = s.scan(ctx, func(name string) error {
			if !snapshotCandidateName(name) || retain[name] {
				return nil
			}
			m, e := s.read(ctx, name)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e != nil {
				changed++
				return nil
			}
			victims = append(victims, m)
			if len(victims) == cap(victims) {
				return batchFull
			}
			return nil
		})
		if e != nil && e != batchFull {
			return errors.Join(errSnapshotPrune, e)
		}
		unverified = max(unverified, changed)
		if len(victims) == 0 {
			break
		}
		for _, m := range victims {
			name, e := s.pruneOne(ctx, m, fault)
			if e == nil {
				continue
			}
			slog.Warn("older backup copy not removed", "folder", name, "reason", failureReason(e))
			failed = errors.Join(errSnapshotPrune, e)
			// Another copy can still be removed, unless the drive is gone.
			if interrupted || ctx.Err() != nil || s.check() != nil || errors.Is(e, errDriveUnsupported) {
				return failed
			}
			retain[m.name()] = true
		}
	}

	if unfinished+unverified > 0 {
		// Names of foreign entries stay out of the log.
		slog.Warn("older backup copies kept", "unverified", unverified, "unfinished", unfinished, "folders", strings.Join(left, " "))
		return errors.Join(errSnapshotPrune, failed)
	}
	return failed
}

// Retain the checked descriptors across the no-clobber rename into a private
// deletion namespace. Recheck both identities before unlink; no recursive
// deletion, no guessed ownership of extra files, no cleanup of partial work
// left by an interrupted invocation. A leftover pruning directory is held.
// After a failure it returns the present name of the copy.
func (s *snapshotStore) pruneOne(ctx context.Context, m snapshotManifest, fault acquisitionFault) (string, error) {
	if e := s.check(); e != nil {
		return m.name(), e
	}
	d, e := openChildDir(s.dir, m.name())
	if e != nil {
		return m.name(), e
	}
	defer d.Close()
	var files [3]*os.File
	var stats [3]unix.Stat_t
	names := [3]string{catalogueName, settingsName, catalogueSnapshotManifest}
	for i, name := range names {
		f, e := openRegularAt(d, name, unix.O_RDONLY, 0)
		if e != nil {
			return m.name(), e
		}
		files[i] = f
		defer f.Close()
		if !privateRegular(f) || unix.Fstat(int(f.Fd()), &stats[i]) != nil {
			return m.name(), errUnsafePath
		}
	}
	checked, e := readRetainedSnapshot(ctx, d, s.owner.ArchiveID, s.archive.permissions)
	if e != nil || checked != m || m.TaskID != s.owner.TaskID {
		return m.name(), errSnapshotPrune
	}
	sameFile := func(i int) bool {
		f, e := openRegularAt(d, names[i], unix.O_RDONLY, 0)
		if e != nil {
			return false
		}
		defer f.Close()
		var st unix.Stat_t
		return privateRegular(f) && sameProbeObject(f, files[i]) && unix.Fstat(int(f.Fd()), &st) == nil && statStable(st, stats[i])
	}
	sameDir := func(name string) bool {
		child, e := openChildDir(s.dir, name)
		if e != nil {
			return false
		}
		defer child.Close()
		return sameSnapshotDirectory(child, d)
	}
	if e = s.check(); e != nil {
		return m.name(), e
	}
	// From here on it is finished even if the backup is stopped. Otherwise a
	// part of the copy would stay for good.
	if ctx.Err() != nil || !sameDir(m.name()) || !sameFile(0) || !sameFile(1) || !sameFile(2) {
		return m.name(), errSnapshotPrune
	}
	deleting := "pruning-" + m.SnapshotID
	if e = giveName(s.dir, m.name(), deleting); e != nil {
		return m.name(), e
	}
	if e = s.dir.Sync(); e != nil {
		return deleting, e
	}
	if e = tripAcquisition(fault, "snapshot-prune-renamed"); e != nil {
		return deleting, e
	}
	for i, name := range names {
		if e = s.check(); e != nil {
			return deleting, e
		}
		if !sameDir(deleting) || !sameFile(i) {
			return deleting, errSnapshotPrune
		}
		if e = removeExactly(d, name, files[i]); e != nil {
			return deleting, e
		}
		if e = d.Sync(); e != nil {
			return deleting, e
		}
		point := "snapshot-prune-database"
		switch i {
		case 1:
			point = "snapshot-prune-settings"
		case 2:
			point = "snapshot-prune-manifest"
		}
		if e = tripAcquisition(fault, point); e != nil {
			return deleting, e
		}
	}
	if e = s.check(); e != nil {
		return deleting, e
	}
	if !sameDir(deleting) {
		return deleting, errSnapshotPrune
	}
	// AT_REMOVEDIR refuses any unexpected remaining entry.
	if e = removeExactly(s.dir, deleting, d); e != nil {
		return presentName(deleting, e), e
	}
	return m.name(), s.dir.Sync()
}
