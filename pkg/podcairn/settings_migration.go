package podcairn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// A v1 settings record is migrated only while the caller owns the archive's
// exclusive configuration and media locks. Its exact bytes are retained in a
// private, verified predecessor backup before the one-transaction table swap.
func migrateSettingsV1ToV2(ctx context.Context, dir *os.File, id string) error {
	if !ownedPrivateDir(dir) || !settingsJournalSafe(dir, false) {
		return errSettingsUncertain
	}
	release, err := reserveSharedDisk(dir, 2*settingsWriteHeadroom)
	if err != nil {
		return errUpgradeBackup
	}
	defer release()
	raw, err := readSettingsFile(dir, settingsName, settingsMaxBytes)
	if err != nil {
		return errSettingsUncertain
	}
	f, err := openRegularAt(dir, settingsName, unix.O_RDONLY, 0)
	if err != nil {
		return errSettingsUncertain
	}
	version, known := settingsFileVersion(f)
	closeErr := f.Close()
	if closeErr != nil || !known || version != 1 {
		return errSettingsVersion
	}
	backups, err := upgradeBackupDir(dir, "backups")
	if err != nil {
		return errUpgradeBackup
	}
	defer backups.Close()
	backup, err := upgradeBackupDir(backups, "settings-v1-to-v2")
	if err != nil {
		return errUpgradeBackup
	}
	defer backup.Close()
	if pathExistsAt(backup, settingsName) {
		old, e := readSettingsFile(backup, settingsName, settingsMaxBytes)
		if e != nil || !bytes.Equal(old, raw) {
			return errUpgradeBackup
		}
	} else if err = privateOutput(backup, settingsName, func(w io.Writer) error {
		n, e := w.Write(raw)
		if e == nil && n != len(raw) {
			e = io.ErrShortWrite
		}
		return e
	}); err != nil {
		return errUpgradeBackup
	}
	if err = backup.Sync(); err != nil {
		return errUpgradeBackup
	}
	if err = backups.Sync(); err != nil {
		return errUpgradeBackup
	}
	if err = dir.Sync(); err != nil {
		return errUpgradeBackup
	}
	backupRaw, err := readSettingsFile(backup, settingsName, settingsMaxBytes)
	if err != nil || !bytes.Equal(raw, backupRaw) {
		return errUpgradeBackup
	}

	path := anchorDir(dir) + "/" + settingsName
	db, err := cataloguePoolMode(path, "rw")
	if err != nil {
		return errLocalSettings
	}
	conn, err := checkedCatalogueConn(ctx, db)
	if err != nil {
		_ = db.Close()
		return errLocalSettings
	}
	var app, versionSQL int
	var schema, integrity string
	if conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != settingsApplicationID || conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&versionSQL) != nil || versionSQL != 1 || conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='preferences'").Scan(&schema) != nil || schema != settingsSchemaV1() || settingsSchemaHash(schema) != settingsV1SchemaFingerprint || conn.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity) != nil || integrity != "ok" {
		_ = conn.Close()
		_ = db.Close()
		return errSettingsVersion
	}
	oldPrefs := defaultLocalPreferences()
	oldFields := oldPrefs.fields()
	oldFields = oldFields[:0]
	for _, field := range oldPrefs.fields() {
		if !introducedInPreferencesV2(field.name) {
			oldFields = append(oldFields, field)
		}
	}
	columns := []string{"archive_id", "revision"}
	for _, field := range oldFields {
		columns = append(columns, field.column())
	}
	query := "SELECT " + strings.Join(columns, ",") + " FROM preferences WHERE singleton=1"
	values := make([]any, len(columns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	if err = conn.QueryRowContext(ctx, query).Scan(dest...); err != nil || values[0] != id {
		_ = conn.Close()
		_ = db.Close()
		return errLocalSettings
	}
	oldRecord := settingsRecord{revision: values[1].(string), saved: make(preferenceValues)}
	for i, field := range oldFields {
		if values[i+2] != nil {
			if err = field.fromSQL(values[i+2]); err != nil {
				_ = conn.Close()
				_ = db.Close()
				return errLocalSettings
			}
			oldRecord.saved[field.name] = field.value()
		}
	}
	if _, _, err = resolveLocalPreferences(oldRecord.saved, nil); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return errLocalSettings
	}
	if err = dir.Sync(); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return errSettingsUncertain
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err == nil {
		_, err = tx.ExecContext(ctx, "DROP TABLE preferences")
		if err == nil {
			_, err = tx.ExecContext(ctx, settingsSchema())
		}
		if err == nil {
			newPrefs := defaultLocalPreferences()
			newFields := newPrefs.fields()
			names := []string{"singleton", "archive_id", "revision"}
			args := []any{int64(1), id, oldRecord.revision}
			for _, field := range newFields {
				names = append(names, field.column())
				if rawValue, ok := oldRecord.saved[field.name]; ok {
					parsed := defaultLocalPreferences()
					if e := parsed.apply(preferenceValues{field.name: rawValue}); e != nil {
						err = e
						break
					}
					args = append(args, field.sqlValueFrom(parsed))
				} else {
					args = append(args, nil)
				}
			}
			if err == nil {
				marks := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
				_, err = tx.ExecContext(ctx, "INSERT INTO preferences("+strings.Join(names, ",")+") VALUES("+marks+")", args...)
			}
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, "PRAGMA user_version=2")
		}
		if err == nil {
			err = validateSettingsV2(ctx, tx, id, oldRecord)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			err = errors.Join(err, tx.Rollback())
		}
	}
	closeErr = errors.Join(conn.Close(), db.Close())
	if err != nil || closeErr != nil {
		return errSettingsUncertain
	}
	f, err = openRegularAt(dir, settingsName, unix.O_RDONLY, 0)
	if err != nil {
		return errSettingsUncertain
	}
	ok := settingsHeaderVersionOK(f, 2)
	syncErr := f.Sync()
	closeErr = f.Close()
	if !ok || errors.Join(syncErr, closeErr, dir.Sync()) != nil {
		return errSettingsUncertain
	}
	return nil
}

func (f preferenceField) sqlValueFrom(p localPreferences) any {
	for _, candidate := range p.fields() {
		if candidate.name == f.name {
			return candidate.sqlValue()
		}
	}
	return nil
}

func validateSettingsV2(ctx context.Context, q catalogueQuery, id string, old settingsRecord) error {
	var version, app int
	var schema, integrity, archiveID, revision string
	if q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || version != 2 || q.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != settingsApplicationID || q.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='preferences'").Scan(&schema) != nil || schema != settingsSchema() || settingsSchemaHash(schema) != settingsSchemaFingerprint || q.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity) != nil || integrity != "ok" || q.QueryRowContext(ctx, "SELECT archive_id,revision FROM preferences WHERE singleton=1").Scan(&archiveID, &revision) != nil || archiveID != id || revision != old.revision {
		return errSettingsUncertain
	}
	var count int
	if q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count) != nil || count != 1 {
		return fmt.Errorf("settings destination schema invalid")
	}
	return nil
}

func readSettingsV1Record(ctx context.Context, dir *os.File, id string) (settingsRecord, error) {
	if !validRootBinding(id) || !ownedPrivateDir(dir) || !settingsJournalSafe(dir, true) {
		return settingsRecord{}, errLocalSettings
	}
	f, e := openRegularAt(dir, settingsName, unix.O_RDONLY, 0)
	if e != nil {
		return settingsRecord{}, errLocalSettings
	}
	version, known := settingsFileVersion(f)
	safe := settingsFileSafe(f, settingsMaxBytes) && known && version == 1
	if f.Close() != nil || !safe {
		return settingsRecord{}, errSettingsVersion
	}
	db, e := cataloguePoolMode(anchorDir(dir)+"/"+settingsName, "ro")
	if e != nil {
		return settingsRecord{}, errLocalSettings
	}
	defer db.Close()
	conn, e := checkedCatalogueConn(ctx, db)
	if e != nil {
		return settingsRecord{}, errLocalSettings
	}
	defer conn.Close()
	var app, versionSQL int
	var schema, integrity string
	if conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != settingsApplicationID || conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&versionSQL) != nil || versionSQL != 1 || conn.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='preferences'").Scan(&schema) != nil || schema != settingsSchemaV1() || settingsSchemaHash(schema) != settingsV1SchemaFingerprint || conn.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity) != nil || integrity != "ok" {
		return settingsRecord{}, errSettingsVersion
	}
	prefs := defaultLocalPreferences()
	fields := prefs.fields()
	cols := []string{"archive_id", "revision"}
	old := fields[:0]
	for _, field := range fields {
		if !introducedInPreferencesV2(field.name) {
			old = append(old, field)
			cols = append(cols, field.column())
		}
	}
	values := make([]any, len(cols))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	if e = conn.QueryRowContext(ctx, "SELECT "+strings.Join(cols, ",")+" FROM preferences WHERE singleton=1").Scan(dest...); e != nil || values[0] != id {
		return settingsRecord{}, errLocalSettings
	}
	record := settingsRecord{revision: values[1].(string), saved: make(preferenceValues)}
	for i, field := range old {
		if values[i+2] != nil {
			if e = field.fromSQL(values[i+2]); e != nil {
				return settingsRecord{}, errLocalSettings
			}
			record.saved[field.name] = field.value()
		}
	}
	if _, _, e = resolveLocalPreferences(record.saved, nil); e != nil {
		return settingsRecord{}, errLocalSettings
	}
	return record, nil
}
