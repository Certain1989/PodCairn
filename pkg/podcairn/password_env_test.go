package podcairn

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const envPasswordFixture = "synthetic-env-password-01"
const envPasswordReplacement = "synthetic-env-password-02"

func environmentBasicConfig(t *testing.T) Config {
	t.Helper()
	cfg := emptyStartupConfig(t)
	cfg.ManagementMode = "basic"
	cfg.AuthUser = "test"
	cfg.PublicOrigin = "https://podcairn.invalid"
	cfg.TrustedProxyIP = "127.0.0.1"
	cfg.ListenAddr = "0.0.0.0:8080"
	t.Setenv("AUTH_HASH_FILE", "")
	t.Setenv("AUTH_PASSWORD", envPasswordFixture)
	cfg.authPasswordHash = LoadConfig().authPasswordHash
	if cfg.authPasswordHash == nil {
		t.Fatal("missing runtime password verifier")
	}
	return cfg
}

func expectEnvironmentBasic(t *testing.T, cfg Config, password string, want int) {
	t.Helper()
	gate, err := managementGate(cfg)
	catMust(t, err)
	handler := gate.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	r := protectedRequest("GET", "/healthz", nil)
	r.Header.Del("Authorization")
	if password != "" {
		r.SetBasicAuth(cfg.AuthUser, password)
	}
	if w := request(handler, r); w.Code != want {
		t.Fatalf("unexpected authentication status %d, want %d", w.Code, want)
	}
}

func TestEnvironmentPasswordStartupAndRotation(t *testing.T) {
	ctx := t.Context()
	cfg := environmentBasicConfig(t)
	r, saved, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, settingsName)
	before, err := os.ReadFile(path)
	catMust(t, err)
	encoded, err := json.Marshal(cfg)
	catMust(t, err)
	for _, secret := range []string{envPasswordFixture, hex.EncodeToString(cfg.authPasswordHash.salt[:]), hex.EncodeToString(cfg.authPasswordHash.digest[:])} {
		if bytes.Contains(before, []byte(secret)) || bytes.Contains(encoded, []byte(secret)) {
			t.Fatal("runtime credential serialized")
		}
	}
	if saved.AuthHashFile != "" {
		t.Fatal("unexpected persisted hash file")
	}
	expectEnvironmentBasic(t, saved, envPasswordFixture, 200)
	expectEnvironmentBasic(t, saved, "", 401)
	expectEnvironmentBasic(t, saved, envPasswordReplacement, 401)
	missing := cfg
	missing.authPasswordHash = nil
	if r, _, err := openStartupArchive(ctx, missing, false, true); err == nil {
		_ = r.Close()
		t.Fatal("missing runtime credential accepted")
	}
	t.Setenv("AUTH_PASSWORD", envPasswordReplacement)
	cfg.authPasswordHash = LoadConfig().authPasswordHash
	// New environment password, old saved settings. No configure or reset.
	cfg.AuthUser = "different-user"
	r, saved, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	if r.id != id || saved.AuthUser != "different-user" {
		t.Fatal("archive binding or settings changed")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	expectEnvironmentBasic(t, saved, envPasswordFixture, 401)
	expectEnvironmentBasic(t, saved, envPasswordReplacement, 200)
	after, err := os.ReadFile(path)
	catMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("password rotation rewrote config")
	}
}

func TestEnvironmentPasswordCredentialSources(t *testing.T) {
	for _, invalid := range []string{"", "too-short", strings.Repeat("x", maxPasswordBytes+1), "synthetic\ninvalid", "synthetic\rinvalid", "synthetic\x00invalid"} {
		if _, err := derivePasswordHash([]byte(invalid)); err == nil {
			t.Fatal("invalid password accepted")
		}
	}
	cfg := environmentBasicConfig(t)
	ctx := t.Context()
	for _, mode := range []string{"headless", "external"} {
		other := cfg
		other.ManagementMode = mode
		if _, err := managementGate(other); err == nil {
			t.Fatal("unexpected password credential accepted outside Basic Auth")
		}
	}
	file := filepath.Join(t.TempDir(), "auth.hash")
	catMust(t, SetPasswordFile(file, strings.NewReader(envPasswordFixture+"\n")))
	both := cfg
	both.AuthHashFile = file
	if _, err := managementGate(both); err == nil {
		t.Fatal("ambiguous credentials accepted")
	}
	if r, _, err := openStartupArchive(ctx, both, false, true); err == nil {
		_ = r.Close()
		t.Fatal("ambiguous credentials initialized archive")
	}
	assertEmptyStartupDir(t, cfg.ConfigDir)
	assertEmptyStartupDir(t, cfg.MediaDir)
	fileCfg := both
	fileCfg.authPasswordHash = nil
	r, saved, err := openStartupArchive(ctx, fileCfg, false, true)
	catMust(t, err)
	catMust(t, r.Close())
	expectEnvironmentBasic(t, saved, envPasswordFixture, 200)
	// Explicitly selected environment credentials replace the external source, never the store.
	r, saved, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	catMust(t, r.Close())
	expectEnvironmentBasic(t, saved, envPasswordFixture, 200)
}

func TestEnvironmentPasswordBackupRestore(t *testing.T) {
	ctx := t.Context()
	cfg := environmentBasicConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	data, err := os.ReadFile(filepath.Join(backup, "config", settingsName))
	catMust(t, err)
	if bytes.Contains(data, []byte(envPasswordFixture)) || bytes.Contains(data, []byte(hex.EncodeToString(cfg.authPasswordHash.digest[:]))) {
		t.Fatal("credential leaked to backup")
	}
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		missing := target
		missing.authPasswordHash = nil
		if err := restoreArchiveMode(ctx, missing, backup, false, logical); err == nil {
			t.Fatal("restore without environment credential succeeded")
		}
		assertEmptyRestoreTargets(t, target)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		r, saved, err := openConfiguredArchive(ctx, target, false)
		catMust(t, err)
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.Close())
		expectEnvironmentBasic(t, saved, envPasswordFixture, 200)
	}
}

// What the command says after a failure is true for the file that is there.
func TestPasswordFileTellsWhatIsThere(t *testing.T) {
	defer func() { syncFolder = (*os.File).Sync }()
	syncFolder = func(*os.File) error { return unix.EIO }
	path := filepath.Join(t.TempDir(), "auth.hash")
	e := SetPasswordFile(path, strings.NewReader(envPasswordFixture+"\n"))
	if text := PasswordFileDiagnostic(e); e == nil || !strings.Contains(text, "written completely") {
		t.Fatal(text)
	}
	b, e := os.ReadFile(path)
	catMust(t, e)
	if _, e = readPasswordHash(path); e != nil {
		t.Fatal(e)
	}
	e = SetPasswordFile(path, strings.NewReader(envPasswordReplacement+"\n"))
	if text := PasswordFileDiagnostic(e); !strings.Contains(text, "taken already") {
		t.Fatal(text)
	}
	assertUpgradeBytes(t, path, b)
	e = SetPasswordFile(filepath.Join(filepath.Dir(path), "missing", "auth.hash"), strings.NewReader(envPasswordFixture+"\n"))
	if text := PasswordFileDiagnostic(e); !strings.HasPrefix(text, "the password file was not written; ") {
		t.Fatal(text)
	}
	// A refused password says nothing about a file that is there.
	if text := PasswordFileDiagnostic(SetPasswordFile(path, strings.NewReader("short"))); !strings.HasPrefix(text, "the password file was not written; ") {
		t.Fatal(text)
	}
	// One that ended in between is no complete file, and nobody is told to delete it.
	dir, e := openAbsoluteDir(filepath.Dir(path))
	catMust(t, e)
	defer dir.Close()
	for _, write := range []func(io.Writer) error{
		func(w io.Writer) error {
			return errors.Join(unix.ENOSPC, func() error { _, e := io.WriteString(w, "part"); return e }())
		},
		func(w io.Writer) error { return w.(*os.File).Close() }, // the end of the file is not confirmed
	} {
		e = commandOutput(dir, "part.hash", write)
		if text := PasswordFileDiagnostic(e); e == nil || !strings.Contains(text, "not written completely") || strings.Contains(text, "delete") {
			t.Fatal(text)
		}
		catMust(t, os.Remove(filepath.Join(filepath.Dir(path), "part.hash")))
	}
	// If the system refuses the file, there is none.
	gone := filepath.Join(filepath.Dir(path), "gone")
	catMust(t, os.Mkdir(gone, 0o700))
	folder, e := openAbsoluteDir(gone)
	catMust(t, e)
	defer folder.Close()
	catMust(t, os.Remove(gone))
	e = commandOutput(folder, "new.hash", func(io.Writer) error { t.Fatal("something was written"); return nil })
	if text := PasswordFileDiagnostic(e); !errors.Is(e, unix.ENOENT) || !strings.Contains(text, "was not written; check") {
		t.Fatal(text, e)
	}
}
