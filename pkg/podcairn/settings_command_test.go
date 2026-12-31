package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSettingsStoppedBootstrapIndependence(t *testing.T) {
	t.Setenv("MANAGEMENT_MODE", "invalid")
	t.Setenv("PUBLIC_ORIGIN", "not an origin")
	t.Setenv("AUTH_PASSWORD", "short")
	t.Setenv("AUTH_HASH_FILE", "/unavailable")
	cfg := LoadStoppedConfig()
	if cfg.ManagementMode != "headless" || cfg.AuthHashFile != "" || cfg.authPasswordHash != nil || cfg.PublicOrigin != "" {
		t.Fatal("stopped settings used HTTP credentials")
	}
}

func TestSettingsStoppedBackupPolicy(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	catMust(t, r.Close())
	var output bytes.Buffer
	invoke := func(action, body string) error {
		output.Reset()
		return runConfigure(ctx, cfg, action, strings.NewReader(body), &output, false)
	}
	read := func() stoppedBackupPolicyStatus {
		t.Helper()
		catMust(t, invoke("backup-policy-list", ""))
		var s stoppedBackupPolicyStatus
		catMust(t, json.Unmarshal(output.Bytes(), &s))
		return s
	}
	initial := read()
	if initial.ArchiveID != id || initial.Enabled {
		t.Fatal("unexpected initial schedule")
	}
	body := func(archive, revision, zone string, keep int) string {
		b, err := json.Marshal(map[string]any{"archive_id": archive, "revision": revision, "enabled": false, "weekdays": 127, "minute": 180, "zone": zone, "keep": keep})
		catMust(t, err)
		return string(b)
	}
	for _, bad := range []string{body(strings.Repeat("a", 32), initial.Revision, "UTC", 3), body(id, initial.Revision, "bad zone", 3), `{"archive_id":"` + id + `","revision":"` + initial.Revision + `","enabled":false}`, strings.TrimSuffix(body(id, initial.Revision, "UTC", 3), "}") + `,"path":"/tmp"}`} {
		if invoke("backup-policy-set", bad) == nil {
			t.Fatal("invalid policy admitted")
		}
	}
	if read() != initial {
		t.Fatal("refusal changed schedule")
	}
	catMust(t, invoke("backup-policy-set", body(id, initial.Revision, "UTC", 3)))
	changed := read()
	if changed.Keep != 3 || changed.Enabled || changed.Revision == initial.Revision {
		t.Fatal("schedule did not update")
	}
	if invoke("backup-policy-set", body(id, initial.Revision, "UTC", 4)) == nil || read() != changed {
		t.Fatal("stale schedule update")
	}
}

func TestSettingsExplicitRecoveryPreservesEvidence(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	id := r.id
	catMust(t, r.Close())
	catPath := filepath.Join(cfg.ConfigDir, catalogueName)
	original := mustReadForward(t, catPath)
	path := filepath.Join(cfg.ConfigDir, settingsName)
	recover := func(binding string) error {
		return runConfigure(ctx, cfg, "recover-defaults", strings.NewReader(`{"archive_id":"`+binding+`","confirm":true}`), &bytes.Buffer{}, false)
	}
	if recover(id) == nil {
		t.Fatal("valid store replaced")
	}
	corrupt := []byte("synthetic corrupt settings bytes")
	catMust(t, os.WriteFile(path, corrupt, 0600))
	if recover(strings.Repeat("a", 32)) == nil {
		t.Fatal("foreign binding accepted")
	}
	assertUpgradeBytes(t, path, corrupt)
	catMust(t, recover(id))
	entries, err := os.ReadDir(cfg.ConfigDir)
	catMust(t, err)
	preserved := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "settings-preserved-") {
			preserved++
			assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, entry.Name(), settingsName), corrupt)
		}
	}
	if preserved != 1 {
		t.Fatal("recovery evidence missing", preserved)
	}
	assertUpgradeBytes(t, catPath, original)
	r, _, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	defer r.Close()
	record, err := r.settings.read(ctx)
	catMust(t, err)
	if r.id != id || len(record.saved) != 0 {
		t.Fatal("recovery changed binding or defaults")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}

func TestSettingsFutureVersionRecoveryRefusal(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	id := r.id
	record, err := r.settings.read(ctx)
	catMust(t, err)
	value := "2h"
	record, err = r.settings.save(ctx, record.revision, map[string]*string{"POLL_INTERVAL": &value}, nil)
	catMust(t, err)
	catMust(t, commitSettingsTransition(ctx, r.settings, settingsVersion+1, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "ALTER TABLE preferences ADD COLUMN future_value INTEGER DEFAULT 1 CHECK(future_value=1)")
		return err
	}, func(ctx context.Context, q catalogueQuery, old settingsRecord) error {
		var archive, revision string
		var poll int64
		var future int
		if err := q.QueryRowContext(ctx, "SELECT archive_id,revision,poll_interval,future_value FROM preferences").Scan(&archive, &revision, &poll, &future); err != nil {
			return err
		}
		if archive != id || revision != old.revision || poll != int64(2*time.Hour) || future != 1 {
			return errUpgradeSchema
		}
		return nil
	}))
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, settingsName)
	before := mustReadForward(t, path)
	identity, err := os.Stat(path)
	catMust(t, err)
	inventory := func(path string) treeInventory {
		t.Helper()
		dir, err := openAbsoluteDir(path)
		catMust(t, err)
		defer dir.Close()
		inv, err := inventoryTree(ctx, dir)
		catMust(t, err)
		return inv
	}
	assertUnchanged := func(config, media treeInventory) {
		t.Helper()
		assertUpgradeBytes(t, path, before)
		current, err := os.Stat(path)
		catMust(t, err)
		if !os.SameFile(identity, current) || identity.Mode() != current.Mode() {
			t.Fatal("future store replaced")
		}
		a, b := inventory(cfg.ConfigDir), inventory(cfg.MediaDir)
		defer a.close()
		defer b.close()
		if !samePortableInventory(ctx, config, a) || !samePortableInventory(ctx, media, b) {
			t.Fatal("refusal changed archive inventory")
		}
	}
	config, media := inventory(cfg.ConfigDir), inventory(cfg.MediaDir)
	defer config.close()
	defer media.close()
	for _, init := range []bool{false, true} {
		if reopened, _, err := openStartupArchive(ctx, cfg, false, init); !errors.Is(err, errSettingsVersion) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("unsupported version admission: %v", err)
		}
		assertUnchanged(config, media)
	}
	invoke := func(action, body string) error {
		return runConfigure(ctx, cfg, action, strings.NewReader(body), &bytes.Buffer{}, false)
	}
	confirmation := `{"archive_id":"` + id + `","confirm":true}`
	if err := invoke("list", ""); !errors.Is(err, errSettingsVersion) {
		t.Fatalf("unsupported version list: %v", err)
	} else if text := ConfigureDiagnostic(err); !strings.Contains(text, "from another PodCairn version") {
		t.Fatal(text)
	} else if text = StartupDiagnostic(startupError("opening the archive", err)); !strings.Contains(text, "from another PodCairn version") {
		t.Fatal(text)
	}
	if err := invoke("recover-defaults", confirmation); !errors.Is(err, errSettingsVersion) {
		t.Fatalf("unsupported version recovery: %v", err)
	}
	assertUnchanged(config, media)

	// Even a recognizable empty rollback journal must not make an older
	// writer create recovery scratch or replace the active future store.
	journal := path + "-journal"
	catMust(t, os.WriteFile(journal, nil, 0600))
	withJournal := inventory(cfg.ConfigDir)
	defer withJournal.close()
	if reopened, _, err := openConfiguredArchive(ctx, cfg, false); !errors.Is(err, errSettingsVersion) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("unsupported version journal admission: %v", err)
	}
	if err := invoke("recover-defaults", confirmation); !errors.Is(err, errSettingsUncertain) {
		t.Fatalf("journal recovery refusal: %v", err)
	}
	assertUnchanged(withJournal, media)
}

func TestSettingsMissingRecovery(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	id := r.id
	catMust(t, r.Close())
	catalogue := filepath.Join(cfg.ConfigDir, catalogueName)
	before := mustReadForward(t, catalogue)
	catMust(t, os.Remove(filepath.Join(cfg.ConfigDir, settingsName)))
	if reopened, _, err := openStartupArchive(ctx, cfg, false, false); err == nil {
		reopened.Close()
		t.Fatal("missing settings implicitly recreated")
	}
	catMust(t, runConfigure(ctx, cfg, "recover-defaults", strings.NewReader(`{"archive_id":"`+id+`","confirm":true}`), &bytes.Buffer{}, false))
	assertUpgradeBytes(t, catalogue, before)
	r, _, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	defer r.Close()
	record, err := r.settings.read(ctx)
	catMust(t, err)
	if r.id != id || len(record.saved) != 0 {
		t.Fatal("missing-store recovery changed binding or defaults")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// What the commands say after a failure is true, also if only the end failed.
func TestCommandsTellWhatHolds(t *testing.T) {
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(t.Context(), cfg, false, true)
	catMust(t, e)
	id := r.id
	catMust(t, r.Close())
	var status settingsStatus
	list := func() {
		var output bytes.Buffer
		catMust(t, runConfigure(t.Context(), cfg, "list", strings.NewReader(""), &output, false))
		catMust(t, json.Unmarshal(output.Bytes(), &status))
	}
	list()
	before := status.Revision
	values := map[string]*string{}
	for name, value := range status.Defaults {
		if _, locked := status.Locked[name]; !locked {
			values[name] = &value
		}
	}
	change, e := json.Marshal(settingsCommand{ArchiveID: id, Revision: before, Values: values})
	catMust(t, e)
	e = runConfigure(t.Context(), cfg, "patch", bytes.NewReader(change), closedOutput{}, false)
	if text := ConfigureDiagnostic(e); !strings.Contains(text, "settings are saved") {
		t.Fatal(e, text)
	}
	if list(); status.Revision == before {
		t.Fatal("not saved")
	}
	e = runConfigure(t.Context(), cfg, "list", strings.NewReader(""), closedOutput{}, false)
	if text := ConfigureDiagnostic(e); text != "the settings were not changed" {
		t.Fatal(text)
	}
	if text := ConfigureDiagnostic(errors.Join(errSettingsUncertain, errCatalogue)); !strings.Contains(text, "not certain") {
		t.Fatal(text)
	}

	if text := StartupDiagnostic(startupError("opening the archive", &movedArchiveError{errors.Join(errRestoreUnsynced, unix.EIO)})); !strings.Contains(text, "restored completely") || strings.Contains(text, "remove") {
		t.Fatal(text)
	}
	defer func() { syncFolder = (*os.File).Sync }()
	syncFolder = func(*os.File) error { return unix.EIO }
	// The mark of a recovery is there, but nothing after it was done.
	catMust(t, os.Remove(filepath.Join(cfg.ConfigDir, settingsName)))
	e = runConfigure(t.Context(), cfg, "recover-defaults", strings.NewReader(`{"archive_id":"`+id+`","confirm":true}`), io.Discard, false)
	if text := ConfigureDiagnostic(e); !strings.Contains(text, "not certain") {
		t.Fatal(text)
	}
	if _, e = os.Stat(filepath.Join(cfg.ConfigDir, settingsRecoveryPending)); e != nil {
		t.Fatal(e)
	}
	path := privateTestDir(t, filepath.Join(t.TempDir(), "config"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	catMust(t, os.WriteFile(filepath.Join(path, restoreMarker), nil, 0o600))
	if text := OfflineDiagnostic(endRestore(dir)); !strings.Contains(text, "The restore is complete") {
		t.Fatal(text)
	}
	if text := OfflineDiagnostic(endRestore(dir)); strings.Contains(text, "is complete") { // no mark there
		t.Fatal(text)
	}
}

// A refusal names the reason that is known, and nothing that is only likely.
func TestRefusedCommandNamesReason(t *testing.T) {
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(t.Context(), cfg, false, true)
	catMust(t, e)
	id := r.id
	list := func() error {
		return runConfigure(t.Context(), cfg, "list", strings.NewReader(""), io.Discard, false)
	}
	expect := func(text, want string) {
		t.Helper()
		if !strings.Contains(text, want) {
			t.Fatal(text)
		}
	}
	expect(ConfigureDiagnostic(list()), "not changed: another PodCairn is using this archive")
	catMust(t, r.Close())
	expect(ManageDiagnostic(errors.Join(errWriterBusy, unix.EIO)), "repeat it: another PodCairn")
	expect(ManageDiagnostic(errors.Join(context.Canceled, errWriterBusy)), "repeat it: it was interrupted")
	expect(ManageDiagnostic(errors.Join(context.Canceled, errCatalogueUncertain)), "not certain")
	expect(ConfigureDiagnostic(runConfigure(t.Context(), cfg, "recover-defaults", strings.NewReader(`{"archive_id":"`+id+`","confirm":true}`), io.Discard, false)), "can be read; use reset")
	expect(ConfigureDiagnostic(errSettingsConflict), "read them again")
	for _, more := range []error{errBudget, errUnsafePath, errOccupied} {
		expect(ConfigureDiagnostic(errors.Join(errSettingsUncertain, more)), "not certain")
	}

	for _, name := range []string{restoreMarker, ".restore-pending", settingsRecoveryPending} {
		path := filepath.Join(cfg.ConfigDir, name)
		catMust(t, os.WriteFile(path, nil, 0o600))
		_, _, e = openStartupArchive(t.Context(), cfg, false, false)
		expect(StartupDiagnostic(startupError("opening the archive", e)), "was not finished here; see the recovery guide")
		expect(ConfigureDiagnostic(list()), "was not finished here")
		catMust(t, os.Remove(path))
	}

	stopped, stop := context.WithCancel(t.Context())
	phase := "opening the archive"
	after := func(ctx context.Context, e error) string {
		return StartupDiagnostic(interruptedStart(ctx, startupError(phase, e)))
	}
	expect(after(stopped, errUnsafePath), "wrong owner")
	stop()
	expect(after(stopped, errUnsafePath), phase+": it was interrupted")
	expect(after(stopped, errCatalogueUncertain), "not certain")
	expect(after(stopped, errRestoreUnsynced), "restored completely")
	expect(after(stopped, &newArchiveError{errUnsafePath}), "new, empty folders")
	expect(after(stopped, &movedArchiveError{errCatalogueUncertain}), "not certain that the last change was saved; check the disk")
	moved := after(stopped, &movedArchiveError{errUnsafePath})
	expect(moved, "interrupted")
	expect(moved, "leave it as it is and copy the backup folder into a new, empty config directory")
	if strings.Contains(moved, "remove") || strings.Contains(moved, "delete") {
		t.Fatal(moved)
	}
}

// interruptingInput interrupts the command that reads it.
type interruptingInput struct{ io.Reader }

func (in interruptingInput) Read(b []byte) (int, error) {
	n, e := in.Reader.Read(b)
	if e == io.EOF {
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)
		time.Sleep(50 * time.Millisecond)
	}
	return n, e
}

func TestInterruptedCommandSaysSo(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGINT) // it never ends the tests
	defer signal.Stop(guard)
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(t.Context(), cfg, false, true)
	catMust(t, e)
	catMust(t, r.Close())
	// The input ends too early, so another error comes after the interruption.
	e = runLocalWithMount(cfg, true, interruptingInput{strings.NewReader(`<opml version="2.0"><body>`)}, io.Discard, false)
	if text := ManageDiagnostic(e); !strings.HasSuffix(text, ": it was interrupted") {
		t.Fatal(e, text)
	}
}
