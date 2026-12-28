package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
)

// A supported future adjacent version can use this stopped-writer transition
// while both archive root locks are held. No predecessor or future version is
// admitted by this release. The compiled transition must supply an exact
// destination schema and preservation validator, never SQL from the archive.
func commitSettingsTransition(ctx context.Context, s *settingsStore, target int, change func(*sql.Tx) error, validate func(context.Context, catalogueQuery, settingsRecord) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnly || s.poisoned || s.recovering || target != settingsVersion+1 || change == nil || validate == nil {
		return errUpgradeSchema
	}
	conn, err := s.connection(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	original, err := readSettingsRecord(ctx, conn, s.id)
	if err != nil {
		return err
	}
	release, err := reserveSharedDisk(s.dir, 2*settingsWriteHeadroom)
	if err != nil {
		return errUpgradeBackup
	}
	defer release()
	if err = verifySettingsUpgradeBackup(ctx, s, target, original); err != nil {
		return err
	}
	check := func(q catalogueQuery) error {
		var version, app int
		var integrity string
		if q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || version != target || q.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != settingsApplicationID || q.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity) != nil || integrity != "ok" {
			return errUpgradeSchema
		}
		return validate(ctx, q, original)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return errUpgradeSchema
	}
	if err = change(tx); err == nil {
		_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", target))
	}
	if err == nil {
		err = check(tx)
	}
	if err != nil {
		if tx.Rollback() != nil || s.checkFile() != nil {
			s.poisoned = true
			return errSettingsUncertain
		}
		return errUpgradeSchema
	}
	if err = tx.Commit(); err != nil {
		s.poisoned = true
		return errSettingsUncertain
	}
	// The old handle is no longer an admitted version, even on success. A
	// future release must reopen with its independently defined new reader.
	s.poisoned = true
	if errors.Join(check(conn), conn.Close(), s.checkFileVersion(target), s.file.Sync(), s.dir.Sync()) != nil {
		return errSettingsUncertain
	}
	return nil
}

func verifySettingsUpgradeBackup(ctx context.Context, s *settingsStore, target int, original settingsRecord) error {
	if s.checkFile() != nil {
		return errUpgradeBackup
	}
	raw, err := readSettingsFile(s.dir, settingsName, settingsMaxBytes)
	if err != nil {
		return errUpgradeBackup
	}
	backups, err := upgradeBackupDir(s.dir, "backups")
	if err != nil {
		return errUpgradeBackup
	}
	defer backups.Close()
	name := fmt.Sprintf("settings-v%d-to-v%d", settingsVersion, target)
	d, err := upgradeBackupDir(backups, name)
	if err != nil {
		return errUpgradeBackup
	}
	defer d.Close()
	if !pathExistsAt(d, settingsName) {
		if !emptyDirectory(d) {
			return errUpgradeBackup
		}
		if err = wholePrivateOutput(d, settingsName, func(w io.Writer) error {
			n, e := w.Write(raw)
			if n != len(raw) && e == nil {
				e = io.ErrShortWrite
			}
			return e
		}); err != nil {
			return errUpgradeBackup
		}
	}
	copyStore, err := openSettingsStore(ctx, d, s.id, true)
	if err != nil {
		return errUpgradeBackup
	}
	got, readErr := copyStore.read(ctx)
	copied, byteErr := readSettingsFile(d, settingsName, settingsMaxBytes)
	if errors.Join(readErr, byteErr, copyStore.file.Sync(), copyStore.Close(), d.Sync(), backups.Sync(), s.dir.Sync()) != nil || !bytes.Equal(raw, copied) || got.revision != original.revision || !maps.Equal(got.saved, original.saved) {
		return errUpgradeBackup
	}
	current, err := readSettingsFile(s.dir, settingsName, settingsMaxBytes)
	if err != nil || !bytes.Equal(current, raw) || s.checkFile() != nil {
		return errUpgradeBackup
	}
	return nil
}
