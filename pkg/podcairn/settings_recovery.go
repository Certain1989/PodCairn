package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"os"

	"golang.org/x/sys/unix"
)

var rollbackJournalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}

// This store never attaches another database. Reject unrecognized journal
// headers and any master-journal trailer before allowing SQLite to see them.
func recognizableSettingsJournal(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	if len(raw) < 8 {
		return bytes.Equal(raw, make([]byte, len(raw)))
	}
	return (bytes.Equal(raw[:8], rollbackJournalMagic) || bytes.Equal(raw[:8], make([]byte, 8))) && !bytes.HasSuffix(raw, rollbackJournalMagic)
}

// A cold journal has not made any database changes durable. For this single
// table store, admit only complete page records matching the original pages.
// A different archive's cold journal must not be discarded as our own.
func coldSettingsJournalMatches(raw, journal []byte) bool {
	if len(journal) == 0 {
		return true
	}
	if len(journal) < 28 {
		return false
	}
	sector := int(binary.BigEndian.Uint32(journal[20:24]))
	page := int(binary.BigEndian.Uint32(journal[24:28]))
	if sector < 512 || sector > 65536 || page < 512 || page > 65536 || sector > len(journal) || (len(journal)-sector)%(page+8) != 0 {
		return false
	}
	for offset := sector; offset < len(journal); offset += page + 8 {
		n := int64(binary.BigEndian.Uint32(journal[offset : offset+4]))
		start := (n - 1) * int64(page)
		if start < 0 || start+int64(page) > int64(len(raw)) || !bytes.Equal(raw[start:start+int64(page)], journal[offset+4:offset+4+page]) {
			return false
		}
	}
	return true
}

func readSettingsFile(dir *os.File, name string, limit int64) ([]byte, error) {
	f, err := openRegularAt(dir, name, unix.O_RDONLY, 0)
	if err != nil {
		return nil, errLocalSettings
	}
	if !settingsFileSafe(f, limit) {
		f.Close()
		return nil, errLocalSettings
	}
	raw, err := readBounded(f, limit)
	if errors.Join(err, f.Close()) != nil {
		return nil, errLocalSettings
	}
	return raw, nil
}

// Before replaying a journal against the bound store, let SQLite recover an
// independently checked private copy and validate its exact schema and
// archive binding. Do not remove suspect source bytes. The two archive locks
// remain held by the caller; scratch never becomes an authority.
func recoverSettingsStore(ctx context.Context, dir *os.File, id string, overrides preferenceValues, admit func(settingsRecord) error) (*settingsStore, error) {
	journalName := settingsName + "-journal"
	raw, err := readSettingsFile(dir, settingsName, settingsMaxBytes)
	if err != nil {
		return nil, err
	}
	// A recognizable unfamiliar version must not even enter recovery scratch.
	if version, known := settingsVersionFromHeader(raw); known && version != settingsVersion {
		return nil, errSettingsVersion
	}
	journal, err := readSettingsFile(dir, journalName, settingsJournalMaxBytes)
	if err != nil || !recognizableSettingsJournal(journal) || !bytes.Contains(raw, []byte(id)) {
		return nil, errLocalSettings
	}
	if !bytes.HasPrefix(journal, rollbackJournalMagic) && !coldSettingsJournalMatches(raw, journal) {
		return nil, errLocalSettings
	}
	// The default floor and any explicit larger reserve apply before scratch I/O.
	floor := defaultLocalPreferences()
	if err := floor.apply(overrides); err != nil {
		return nil, err
	}
	conservative := defaultDiskReserve()
	conservative.absolute = max(conservative.absolute, floor.reserve.absolute)
	conservative.percent = max(conservative.percent, floor.reserve.percent)
	if err := sharedDisk.setDeploymentPolicy(conservative); err != nil {
		return nil, err
	}
	release, err := reserveEssentialDisk(dir, settingsWriteHeadroom)
	if err != nil {
		return nil, err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	const name = settingsRecoveryScratch
	scratch, err := mkdirOwned(dir, name)
	if err != nil {
		return nil, errLocalSettings
	}
	// An interrupted or uncertain attempt retains the private copy as evidence.
	// Remove only the two exact files we exclusively create, and only after
	// successful verification/recovery of the original.
	defer scratch.Close()
	// A deterministic, exclusively created directory prevents repeated failed
	// opens from accumulating copies. If preflight is interrupted, preserve it
	// and refuse ordinary admission until an operator inspects the evidence.
	for _, item := range []struct {
		name string
		data []byte
	}{{settingsName, raw}, {journalName, journal}} {
		if err = privateOutput(scratch, item.name, func(w io.Writer) error {
			n, err := w.Write(item.data)
			if n != len(item.data) && err == nil {
				err = io.ErrShortWrite
			}
			return err
		}); err != nil {
			return nil, errSettingsUncertain
		}
	}
	clone, err := openSettingsStoreFile(ctx, scratch, id, false, true)
	if err != nil {
		return nil, errLocalSettings
	}
	expected, err := finishSettingsRecovery(ctx, clone)
	if errors.Join(err, clone.Close()) != nil {
		return nil, errLocalSettings
	}
	// Validate the full candidate before SQLite can touch the original.
	_, effective, err := resolveLocalPreferences(expected.saved, overrides)
	if err != nil {
		return nil, errors.Join(err, removeVerifiedSettingsScratch(dir, scratch))
	}
	release()
	release = nil
	// All deterministic archive/command admission must succeed before the
	// original journal is presented to SQLite. The scratch record is evidence,
	// not a replacement authority.
	if admit != nil {
		if err = admit(expected); err != nil {
			return nil, errors.Join(err, removeVerifiedSettingsScratch(dir, scratch))
		}
	}
	conservative.absolute = max(conservative.absolute, effective.reserve.absolute)
	conservative.percent = max(conservative.percent, effective.reserve.percent)
	if err = sharedDisk.setDeploymentPolicy(conservative); err != nil {
		return nil, errors.Join(err, removeVerifiedSettingsScratch(dir, scratch))
	}
	release, err = reserveEssentialDisk(dir, settingsWriteHeadroom)
	if err != nil {
		return nil, errors.Join(err, removeVerifiedSettingsScratch(dir, scratch))
	}
	// Verify that the checked source bytes have not changed during preflight.
	current, err := readSettingsFile(dir, settingsName, settingsMaxBytes)
	currentJournal, journalErr := readSettingsFile(dir, journalName, settingsJournalMaxBytes)
	if err != nil || journalErr != nil || !bytes.Equal(raw, current) || !bytes.Equal(journal, currentJournal) {
		return nil, errLocalSettings
	}
	store, err := openSettingsStoreFile(ctx, dir, id, false, true)
	if err != nil {
		return nil, errSettingsUncertain
	}
	actual, err := finishSettingsRecovery(ctx, store)
	if err != nil || actual.revision != expected.revision || !maps.Equal(actual.saved, expected.saved) {
		store.Close()
		return nil, errSettingsUncertain
	}
	if removeVerifiedSettingsScratch(dir, scratch) != nil {
		store.Close()
		return nil, errSettingsUncertain
	}
	return store, nil
}

// A fully verified scratch copy has exactly one private file and no journal.
// This also permits cleanup on predictable preflight refusal, before the
// original has been opened for recovery. Never clean an uncertain copy.
func removeVerifiedSettingsScratch(dir, scratch *os.File) error {
	reopened, err := openChildDir(dir, settingsRecoveryScratch)
	if err != nil {
		return errSettingsUncertain
	}
	a, ae := reopened.Stat()
	b, be := scratch.Stat()
	if errors.Join(ae, be, reopened.Close()) != nil || !os.SameFile(a, b) || !ownedPrivateDir(scratch) {
		return errSettingsUncertain
	}
	if _, err = scratch.Seek(0, io.SeekStart); err != nil {
		return errSettingsUncertain
	}
	entries, err := scratch.ReadDir(2)
	if err != nil && err != io.EOF || len(entries) != 1 || entries[0].Name() != settingsName {
		return errSettingsUncertain
	}
	f, err := openRegularAt(scratch, settingsName, unix.O_RDONLY, 0)
	if err != nil {
		return errSettingsUncertain
	}
	valid := settingsHeaderOK(f)
	if f.Close() != nil || !valid {
		return errSettingsUncertain
	}
	if unix.Unlinkat(int(scratch.Fd()), settingsName, 0) != nil || scratch.Sync() != nil || unix.Unlinkat(int(dir.Fd()), settingsRecoveryScratch, unix.AT_REMOVEDIR) != nil || dir.Sync() != nil {
		return errSettingsUncertain
	}
	return nil
}

// A cold journal may remain after a read. Let SQLite complete an unchanged
// transaction, then verify the exact record and require the journal to be gone.
func finishSettingsRecovery(ctx context.Context, s *settingsStore) (settingsRecord, error) {
	before, err := s.read(ctx)
	if err != nil {
		return settingsRecord{}, err
	}
	if pathExistsAt(s.dir, settingsName+"-journal") {
		conn, err := s.connection(ctx)
		if err != nil {
			return settingsRecord{}, err
		}
		tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
		if err == nil {
			var temp string
			temp, err = randomName("")
			if err == nil {
				_, err = tx.ExecContext(ctx, "UPDATE preferences SET revision=? WHERE singleton=1 AND archive_id=?", temp, s.id)
			}
			if err == nil {
				_, err = tx.ExecContext(ctx, "UPDATE preferences SET revision=? WHERE singleton=1 AND archive_id=?", before.revision, s.id)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				err = errors.Join(err, tx.Rollback())
			}
		}
		if errors.Join(err, conn.Close()) != nil {
			return settingsRecord{}, errSettingsUncertain
		}
	}
	s.recovering = false
	after, err := s.read(ctx)
	if err != nil || after.revision != before.revision || !maps.Equal(after.saved, before.saved) || s.dir.Sync() != nil {
		return settingsRecord{}, errSettingsUncertain
	}
	return after, nil
}
