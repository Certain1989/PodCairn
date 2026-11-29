package podstash

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const envPasswordFixture = "synthetic-env-password-01"
const envPasswordReplacement = "synthetic-env-password-02"

func environmentBasicConfig(t *testing.T) Config {
	t.Helper()
	cfg := emptyStartupConfig(t)
	cfg.ManagementMode = "basic"
	cfg.AuthUser = "test"
	cfg.PublicOrigin = "https://podstash.invalid"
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
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, saved, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, archiveConfigName)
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
	if r.id != id || saved.AuthUser != "test" {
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
	ctx := context.Background()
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
	// A supplied environment password must not silently replace the saved
	// file credential or downgrade a previously configured archive.
	if r, _, err := openStartupArchive(ctx, cfg, false, false); err == nil {
		_ = r.Close()
		t.Fatal("saved file credential silently replaced")
	}
	// Explicit stopped configuration change to environment mode works.
	r, err = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, err)
	catMust(t, writeArchiveConfig(r, cfg, false))
	catMust(t, r.Close())
	r, saved, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	catMust(t, r.Close())
	expectEnvironmentBasic(t, saved, envPasswordFixture, 200)
}

func TestEnvironmentPasswordBackupRestore(t *testing.T) {
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	data, err := os.ReadFile(filepath.Join(backup, "config", archiveConfigName))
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
