package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const settingsTestID = "0123456789abcdef0123456789abcdef"

func testSettingsStore(t *testing.T) (*settingsStore, *os.File) {
	t.Helper()
	path := t.TempDir()
	catMust(t, os.Chmod(path, 0700))
	dir, err := openAbsoluteDir(path)
	catMust(t, err)
	t.Cleanup(func() { catMust(t, dir.Close()) })
	store, err := initSettingsStore(t.Context(), dir, settingsTestID)
	catMust(t, err)
	t.Cleanup(func() { catMust(t, store.Close()) })
	return store, dir
}

func TestSettingsStoreTypedLifecycle(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	initial, err := s.read(ctx)
	catMust(t, err)
	if len(initial.saved) != 0 || !validRootBinding(initial.revision) {
		t.Fatal("fresh store must contain only an empty preference row")
	}
	off, zero, two, yes := "off", "0", "120s", "true"
	changed, err := s.save(ctx, initial.revision, map[string]*string{"POLL_INTERVAL": &two, "VERIFY_INTERVAL": &off, "DISK_RESERVE_PERCENT": &zero, "DIRECTORY_APPLE": &yes}, nil)
	catMust(t, err)
	if changed.revision == initial.revision || changed.saved["POLL_INTERVAL"] != "2m0s" {
		t.Fatal("save did not canonicalize and advance revision")
	}
	got, err := s.read(ctx)
	catMust(t, err)
	if got.revision != changed.revision || !maps.Equal(got.saved, changed.saved) {
		t.Fatal("typed row did not round-trip")
	}
	same, err := s.save(ctx, changed.revision, map[string]*string{"POLL_INTERVAL": &two}, nil)
	catMust(t, err)
	if same.revision != changed.revision {
		t.Fatal("no-op advanced revision")
	}
	reset, err := s.save(ctx, changed.revision, map[string]*string{"VERIFY_INTERVAL": nil}, nil)
	catMust(t, err)
	if _, ok := reset.saved["VERIFY_INTERVAL"]; ok {
		t.Fatal("reset did not remove the saved preference")
	}
	catMust(t, s.Close())
	reader, err := openSettingsStore(ctx, dir, settingsTestID, true)
	catMust(t, err)
	defer reader.Close()
	got, err = reader.read(ctx)
	catMust(t, err)
	if got.revision != reset.revision || !maps.Equal(got.saved, reset.saved) {
		t.Fatal("closed store did not reopen")
	}
	if _, err = reader.save(ctx, got.revision, nil, nil); err == nil {
		t.Fatal("read-only store accepted a write")
	}
}

func TestSettingsStoreAtomicRefusals(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	initial, err := s.read(ctx)
	catMust(t, err)
	path := filepath.Join(anchorDir(dir), settingsName)
	before, err := os.ReadFile(path)
	catMust(t, err)
	one, three, bad := "1", "3", "invalid"
	for _, tc := range []struct {
		revision  string
		patch     map[string]*string
		overrides preferenceValues
	}{
		{"stale", map[string]*string{"DIRECTORY_APPLE": &one}, nil},
		{initial.revision, map[string]*string{"AUTH_PASSWORD": &bad}, nil},
		{initial.revision, map[string]*string{"RSS_MAX_REQUESTS": &three}, nil},
		{initial.revision, map[string]*string{"POLL_INTERVAL": nil}, preferenceValues{"POLL_INTERVAL": "2m"}},
		{initial.revision, map[string]*string{"DIRECTORY_APPLE": &bad}, nil},
	} {
		if _, err = s.save(ctx, tc.revision, tc.patch, tc.overrides); err == nil {
			t.Fatal("invalid or stale edit accepted")
		}
		after, err := os.ReadFile(path)
		catMust(t, err)
		if !bytes.Equal(before, after) {
			t.Fatal("refused edit changed persistent bytes")
		}
	}
	if _, err = s.save(ctx, "stale", nil, nil); !errors.Is(err, errSettingsConflict) {
		t.Fatal("missing conflict classification")
	}
}

func TestSettingsStoreUnsafeOpen(t *testing.T) {
	for _, tc := range []string{"missing", "wrong-binding", "symlink", "hardlink", "public-mode", "wal", "journal-symlink", "version", "corrupt", "replaced"} {
		t.Run(tc, func(t *testing.T) {
			s, dir := testSettingsStore(t)
			ctx := t.Context()
			path := filepath.Join(anchorDir(dir), settingsName)
			id := settingsTestID
			if tc != "replaced" {
				catMust(t, s.Close())
			}
			switch tc {
			case "missing":
				catMust(t, os.Remove(path))
			case "wrong-binding":
				id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			case "symlink":
				catMust(t, os.Rename(path, path+"-original"))
				catMust(t, os.Symlink(path+"-original", path))
			case "hardlink":
				catMust(t, os.Link(path, path+"-alias"))
			case "public-mode":
				catMust(t, os.Chmod(path, 0644))
			case "wal":
				catMust(t, os.WriteFile(path+"-wal", nil, 0600))
			case "journal-symlink":
				catMust(t, os.Symlink(path, path+"-journal"))
			case "version", "corrupt":
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				catMust(t, err)
				offset := int64(60)
				if tc == "corrupt" {
					offset = 0
				}
				_, err = f.WriteAt([]byte{0, 0, 0, 99}, offset)
				catMust(t, err)
				catMust(t, f.Close())
			case "replaced":
				original, err := os.ReadFile(path)
				catMust(t, err)
				catMust(t, os.Rename(path, path+"-original"))
				catMust(t, os.WriteFile(path, original, 0600))
				if _, err := s.read(ctx); err == nil {
					t.Fatal("replaced inode accepted")
				}
				return
			}
			if reopened, err := openSettingsStore(ctx, dir, id, false); err == nil {
				reopened.Close()
				t.Fatal("unsafe settings admitted")
			}
		})
	}
}

func TestSettingsStoreJournalRecovery(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	before, err := s.read(ctx)
	catMust(t, err)
	path := filepath.Join(anchorDir(dir), settingsName)
	conn, err := s.connection(ctx)
	catMust(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE preferences SET poll_interval=120000000000")
	catMust(t, err)
	journal, err := os.ReadFile(path + "-journal")
	catMust(t, err)
	catMust(t, tx.Rollback())
	catMust(t, conn.Close())
	catMust(t, s.Close())
	catMust(t, os.WriteFile(path+"-journal", journal, 0600))
	if reader, err := openSettingsStore(ctx, dir, settingsTestID, true); err == nil {
		reader.Close()
		t.Fatal("read-only journal recovery accepted")
	}
	// The scratch copy may establish a valid saved vector whose explicit
	// environment override is invalid. The refusal must preserve the original
	// and permit a normal retry after correcting that override.
	raw := mustReadForward(t, path)
	if reopened, err := openSettingsStoreWithOverrides(ctx, dir, settingsTestID, false, preferenceValues{"RSS_MAX_REQUESTS": "1"}); err == nil {
		reopened.Close()
		t.Fatal("invalid effective vector admitted")
	}
	assertUpgradeBytes(t, path, raw)
	assertUpgradeBytes(t, path+"-journal", journal)
	if pathExistsAt(dir, settingsRecoveryScratch) {
		t.Fatal("predictable refusal retained scratch")
	}
	recovered, err := openSettingsStore(ctx, dir, settingsTestID, false)
	catMust(t, err)
	defer recovered.Close()
	after, err := recovered.read(ctx)
	catMust(t, err)
	if after.revision != before.revision || !maps.Equal(after.saved, before.saved) || pathExistsAt(dir, settingsName+"-journal") {
		t.Fatal("journal recovery changed the saved record or left journal")
	}
}

func TestSettingsStoreReserveRefusal(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	initial, err := s.read(ctx)
	catMust(t, err)
	path := filepath.Join(anchorDir(dir), settingsName)
	before, err := os.ReadFile(path)
	catMust(t, err)
	catMust(t, sharedDisk.setDeploymentPolicy(diskReservePolicy{absolute: 1 << 62, rest: 1 << 62}))
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	two := "2m"
	if _, err := s.save(ctx, initial.revision, map[string]*string{"POLL_INTERVAL": &two}, nil); err == nil {
		t.Fatal("save exceeded disk reserve")
	}
	after, err := os.ReadFile(path)
	catMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("refused reservation changed persistent bytes")
	}
}

func TestSettingsStoreForeignJournal(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	path := filepath.Join(anchorDir(dir), settingsName)
	catMust(t, s.Close())
	before, err := os.ReadFile(path)
	catMust(t, err)
	otherPath := t.TempDir()
	catMust(t, os.Chmod(otherPath, 0700))
	other, err := openAbsoluteDir(otherPath)
	catMust(t, err)
	defer other.Close()
	foreign, err := initSettingsStore(ctx, other, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	catMust(t, err)
	defer foreign.Close()
	conn, err := foreign.connection(ctx)
	catMust(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE preferences SET poll_interval=120000000000")
	catMust(t, err)
	journal, err := os.ReadFile(filepath.Join(otherPath, settingsName+"-journal"))
	catMust(t, err)
	catMust(t, tx.Rollback())
	catMust(t, conn.Close())
	catMust(t, os.WriteFile(path+"-journal", journal, 0600))
	if reopened, err := openSettingsStore(ctx, dir, settingsTestID, false); err == nil {
		reopened.Close()
		t.Fatal("foreign journal accepted")
	}
	after, err := os.ReadFile(path)
	catMust(t, err)
	held, err := os.ReadFile(path + "-journal")
	catMust(t, err)
	if !bytes.Equal(before, after) || !bytes.Equal(held, journal) {
		t.Fatal("foreign evidence modified")
	}
}

func TestSettingsStoreValidatesPolicyRangesOnLoad(t *testing.T) {
	s, dir := testSettingsStore(t)
	ctx := t.Context()
	conn, err := s.connection(ctx)
	catMust(t, err)
	// The file schema only states structure; an out-of-policy saved value
	// written by another writer must still be refused when loaded.
	_, err = conn.ExecContext(ctx, "UPDATE preferences SET poll_interval=1")
	catMust(t, err)
	catMust(t, conn.Close())
	catMust(t, s.Close())
	if reopened, err := openSettingsStore(ctx, dir, settingsTestID, false); err == nil {
		reopened.Close()
		t.Fatal("out-of-policy saved preference admitted")
	}
}

// Whoever leaves the page while something is saved ends only that attempt.
func TestSettingsOutlastEndedRequest(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	s := r.settings
	revision := func() string {
		t.Helper()
		record, e := s.read(t.Context())
		catMust(t, e)
		return record.revision
	}
	before := revision()
	ctx, cancel := context.WithCancel(t.Context())
	s.mu.Lock()
	conn, e := s.connection(t.Context())
	catMust(t, e)
	e = s.change(ctx, conn, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE preferences SET revision=?`, strings.Repeat("0", 32))
		cancel()
		return e
	})
	catMust(t, conn.Close())
	s.mu.Unlock()
	if !errors.Is(e, context.Canceled) || revision() != before {
		t.Fatal("saved for an ended request", e)
	}
	for i := range 600 {
		record, e := s.read(t.Context())
		if e != nil {
			t.Fatal("round", i, e)
		}
		interval := fmt.Sprint(2+i%2, "h")
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i*37%2000)*time.Microsecond)
		saved, e := s.save(ctx, record.revision, map[string]*string{"POLL_INTERVAL": &interval}, nil)
		cancel()
		if now := revision(); e == nil && now != saved.revision || e != nil && now != record.revision {
			t.Fatal("round", i, "another result than reported", e)
		}
	}
}
