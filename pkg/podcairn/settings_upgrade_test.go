package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestSettingsSyntheticForwardTransition(t *testing.T) {
	ctx := t.Context()
	s, dir := testSettingsStore(t)
	rec, err := s.read(ctx)
	catMust(t, err)
	v := "2h"
	rec, err = s.save(ctx, rec.revision, map[string]*string{"POLL_INTERVAL": &v}, nil)
	catMust(t, err)
	path := filepath.Join(anchorDir(dir), settingsName)
	before := mustReadForward(t, path)
	const next = settingsVersion + 1
	const ddl = "ALTER TABLE preferences ADD COLUMN future_value INTEGER CHECK(future_value=1)"
	// Construct the expected schema in an independent in-memory database.
	db, err := sql.Open("sqlite", ":memory:")
	catMust(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, settingsSchema())
	catMust(t, err)
	_, err = db.ExecContext(ctx, ddl)
	catMust(t, err)
	var expected string
	catMust(t, db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name='preferences'").Scan(&expected))
	change := func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, ddl); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "UPDATE preferences SET future_value=1")
		return e
	}
	validate := func(ctx context.Context, q catalogueQuery, old settingsRecord) error {
		var schema, id, revision string
		var poll int64
		var future, count int
		if q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count) != nil || count != 1 || q.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name='preferences'").Scan(&schema) != nil || schema != expected || q.QueryRowContext(ctx, "SELECT archive_id,revision,poll_interval,future_value FROM preferences").Scan(&id, &revision, &poll, &future) != nil || id != settingsTestID || revision != old.revision || poll != 7200000000000 || future != 1 {
			return errUpgradeSchema
		}
		return nil
	}
	if !errors.Is(commitSettingsTransition(ctx, s, settingsVersion, change, validate), errUpgradeSchema) {
		t.Fatal("wrong direction admitted")
	}
	if !errors.Is(commitSettingsTransition(ctx, s, next, change, func(context.Context, catalogueQuery, settingsRecord) error { return errUpgradeSchema }), errUpgradeSchema) {
		t.Fatal("invalid target committed")
	}
	assertUpgradeBytes(t, path, before)
	backup := filepath.Join(anchorDir(dir), "backups", fmt.Sprintf("settings-v%d-to-v%d", settingsVersion, settingsVersion+1), settingsName)
	assertUpgradeBytes(t, backup, before)
	catMust(t, commitSettingsTransition(ctx, s, next, change, validate))
	assertUpgradeBytes(t, backup, before)
	if _, err = s.read(ctx); err == nil {
		t.Fatal("old handle admitted future schema")
	}
	catMust(t, s.Close())
	if reopened, err := openSettingsStore(ctx, dir, settingsTestID, false); err == nil {
		reopened.Close()
		t.Fatal("unregistered version admitted")
	}
}
