package podcairn

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Interrupt a real SQLite transaction after dirty pages have reached the
// database, rather than only recreating a cold rollback-journal fixture.
func TestSettingsStoreHotJournal(t *testing.T) {
	const child = "PODCAIRN_TEST_SETTINGS_HOT_JOURNAL"
	if path := os.Getenv(child); path != "" {
		killSettingsTransaction(t, path)
		return
	}
	s, dir := testSettingsStore(t)
	before, err := s.read(t.Context())
	catMust(t, err)
	path := filepath.Join(dir.Name(), settingsName)
	original := mustReadForward(t, path)
	catMust(t, s.Close())

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSettingsStoreHotJournal$")
	cmd.Env = append(os.Environ(), child+"="+dir.Name())
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child was not killed: %v %s", err, out)
	}
	journal := mustReadForward(t, path+"-journal")
	if !bytes.HasPrefix(journal, rollbackJournalMagic) || bytes.Equal(original, mustReadForward(t, path)) {
		t.Fatal("fixture did not leave actual dirty pages and a hot journal")
	}

	recovered, err := openSettingsStore(t.Context(), dir, settingsTestID, false)
	catMust(t, err)
	defer recovered.Close()
	got, err := recovered.read(t.Context())
	catMust(t, err)
	if got.revision != before.revision || len(got.saved) != 0 || pathExistsAt(dir, settingsName+"-journal") || pathExistsAt(dir, settingsRecoveryScratch) {
		t.Fatal("hot recovery did not restore the original record and clean scratch")
	}
}

func killSettingsTransaction(t *testing.T, path string) {
	ctx := t.Context()
	dir, err := openAbsoluteDir(path)
	catMust(t, err)
	defer dir.Close()
	s, err := openSettingsStore(ctx, dir, settingsTestID, false)
	catMust(t, err)
	defer s.Close()
	conn, err := s.connection(ctx)
	catMust(t, err)
	defer conn.Close()
	// Use a synthetic additional table within the uncommitted transaction to
	// force page spill in the otherwise tiny database. Production saves do
	// not change the schema. Recovery must restore the exact original schema.
	_, err = conn.ExecContext(ctx, "PRAGMA cache_size=1; PRAGMA cache_spill=1")
	catMust(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	catMust(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE preferences SET poll_interval=120000000000; CREATE TABLE spill(x BLOB)")
	catMust(t, err)
	for range 64 {
		_, err = tx.ExecContext(ctx, "INSERT INTO spill VALUES(zeroblob(4096))")
		catMust(t, err)
	}
	journal := mustReadForward(t, filepath.Join(path, settingsName+"-journal"))
	if !bytes.HasPrefix(journal, rollbackJournalMagic) {
		t.Fatal("actual hot journal not established")
	}
	catMust(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
	t.Fatal("child not killed")
}

// RLIMIT_FSIZE induces an actual kernel write failure after admission. The
// subprocess limits its own disposable store, not any other test or service.
func TestSettingsStoreShortWrite(t *testing.T) {
	const child = "PODCAIRN_TEST_SETTINGS_SHORT_WRITE"
	if path := os.Getenv(child); path != "" {
		failSettingsWrite(t, path)
		return
	}
	s, dir := testSettingsStore(t)
	before, err := s.read(t.Context())
	catMust(t, err)
	catMust(t, s.Close())
	path := filepath.Join(dir.Name(), settingsName)
	original := mustReadForward(t, path)

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^TestSettingsStoreShortWrite$")
	cmd.Env = append(os.Environ(), child+"="+dir.Name())
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	catMust(t, err)
	assertUpgradeBytes(t, path, original)

	recovered, err := openSettingsStore(t.Context(), dir, settingsTestID, false)
	catMust(t, err)
	defer recovered.Close()
	got, err := recovered.read(t.Context())
	catMust(t, err)
	if got.revision != before.revision || len(got.saved) != 0 {
		t.Fatal("failed save changed the original record")
	}
	value := "2m"
	changed, err := recovered.save(t.Context(), got.revision, map[string]*string{"POLL_INTERVAL": &value}, nil)
	catMust(t, err)
	if changed.revision == before.revision || changed.saved["POLL_INTERVAL"] != "2m0s" {
		t.Fatal("normal retry failed")
	}
}

func failSettingsWrite(t *testing.T, path string) {
	ctx := t.Context()
	dir, err := openAbsoluteDir(path)
	catMust(t, err)
	defer dir.Close()
	s, err := openSettingsStore(ctx, dir, settingsTestID, false)
	catMust(t, err)
	defer s.Close()
	before, err := s.read(ctx)
	catMust(t, err)
	var old unix.Rlimit
	catMust(t, unix.Getrlimit(unix.RLIMIT_FSIZE, &old))
	limit := old
	limit.Cur = 1024
	signal.Ignore(syscall.SIGXFSZ)
	catMust(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &limit))
	value := "2m"
	_, saveErr := s.save(ctx, before.revision, map[string]*string{"POLL_INTERVAL": &value}, nil)
	catMust(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &old))
	signal.Reset(syscall.SIGXFSZ)
	if saveErr == nil {
		t.Fatal("file size limit did not cause actual save failure")
	}
	t.Logf("actual file-size-limited save refused: %v", saveErr)
}
