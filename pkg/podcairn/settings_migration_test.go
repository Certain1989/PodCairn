package podcairn

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsV1ForwardMigrationPreservesSavedPreferences(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	id := r.id
	if err := r.settings.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(anchorDir(r.config), settingsName)
	db, err := cataloguePoolMode(path, "rw")
	catMust(t, err)
	conn, err := checkedCatalogueConn(ctx, db)
	catMust(t, err)
	var revision string
	catMust(t, conn.QueryRowContext(ctx, `SELECT revision FROM preferences WHERE singleton=1`).Scan(&revision))
	tx, err := conn.BeginTx(ctx, nil)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, `DROP TABLE preferences`)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, settingsSchemaV1())
	catMust(t, err)
	legacy := defaultLocalPreferences()
	fields := legacy.fields()
	columns := []string{"singleton", "archive_id", "revision"}
	args := []any{int64(1), id, revision}
	for _, f := range fields {
		if introducedInPreferencesV2(f.name) {
			continue
		}
		columns = append(columns, f.column())
		value := f.sqlValue()
		if f.name == "LOG_FORMAT" {
			value = "json"
		}
		if f.name == "VERIFY_INTERVAL" {
			value = int64(36 * time.Hour)
		}
		args = append(args, value)
	}
	marks := ""
	for range args {
		marks += "?,"
	}
	marks = marks[:len(marks)-1]
	_, err = tx.ExecContext(ctx, "INSERT INTO preferences("+strings.Join(columns, ",")+") VALUES("+marks+")", args...)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", 1))
	catMust(t, err)
	catMust(t, tx.Commit())
	catMust(t, errors.Join(conn.Close(), db.Close()))
	catMust(t, r.Close())
	migrated, err := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer migrated.Close()
	record, err := migrated.settings.read(ctx)
	catMust(t, err)
	if record.saved["LOG_FORMAT"] != "json" || record.saved["VERIFY_INTERVAL"] != (36*time.Hour).String() || record.saved["VERIFY_RSS_HINTS"] != "" || migrated.configuration.activePreferences.verifyRSSHints {
		t.Fatalf("migration lost or changed settings: %#v", record.saved)
	}
	backup, err := openArchiveDir(filepath.Join(config, "backups", "settings-v1-to-v2"))
	catMust(t, err)
	defer backup.Close()
	if !pathExistsAt(backup, settingsName) {
		t.Fatal("verified predecessor backup missing")
	}
	legacyRecord, err := readSettingsV1Record(ctx, backup, id)
	catMust(t, err)
	if legacyRecord.saved["LOG_FORMAT"] != "json" || legacyRecord.saved["VERIFY_INTERVAL"] != (36*time.Hour).String() {
		t.Fatalf("private predecessor copy lost evidence: %#v", legacyRecord.saved)
	}
	catMust(t, migrated.catalogue.fullIntegrity(ctx))
}
