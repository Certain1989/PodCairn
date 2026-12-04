package podcairn

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExplicitDeploymentOverridesAreTransientAndFailClosed(t *testing.T) {
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, archiveConfigName)
	before, e := os.ReadFile(path)
	catMust(t, e)
	changed := cfg
	changed.PublicOrigin = "https://changed.invalid"
	changed.TrustedProxyIP = ""
	changed.TrustedProxyHost = "synthetic-proxy"
	changed.PollInterval = 3 * time.Minute
	changed.VerifyInterval = 24 * time.Hour
	changed.LogFormat = "json"
	changed.deploymentOverrides = map[string]bool{"PUBLIC_ORIGIN": true, "TRUSTED_PROXY_HOST": true, "POLL_INTERVAL": true, "VERIFY_INTERVAL": true, "LOG_FORMAT": true}
	r, saved, e := openStartupArchive(ctx, changed, false, false)
	catMust(t, e)
	if r.id != id || saved.PublicOrigin != changed.PublicOrigin || saved.TrustedProxyHost != changed.TrustedProxyHost || saved.TrustedProxyIP != "" || saved.PollInterval != 3*time.Minute || saved.VerifyInterval != 24*time.Hour || saved.LogFormat != "json" {
		t.Fatal("explicit overrides not applied")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	after, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(before, after) || bytes.Contains(after, []byte(envPasswordFixture)) {
		t.Fatal("runtime overlay changed saved configuration")
	}
	// Local management uses the same transient deployment overlay.
	r, saved, e = openConfiguredArchive(ctx, changed, false)
	catMust(t, e)
	if saved.PublicOrigin != changed.PublicOrigin || saved.TrustedProxyHost != changed.TrustedProxyHost || saved.PollInterval != changed.PollInterval {
		t.Fatal("local management did not use effective deployment configuration")
	}
	catMust(t, r.Close())
	fallback := cfg
	fallback.deploymentOverrides = nil
	r, saved, e = openStartupArchive(ctx, fallback, false, false)
	catMust(t, e)
	if saved.PublicOrigin != cfg.PublicOrigin || saved.TrustedProxyIP != cfg.TrustedProxyIP || saved.TrustedProxyHost != cfg.TrustedProxyHost || saved.PollInterval != cfg.PollInterval || saved.VerifyInterval != cfg.VerifyInterval || saved.LogFormat != cfg.LogFormat {
		t.Fatal("omitted values did not restore explicit saved fallback")
	}
	catMust(t, r.Close())
	bad := changed
	bad.PublicOrigin = "http://invalid.invalid"
	if r, _, e = openStartupArchive(ctx, bad, false, false); e == nil {
		r.Close()
		t.Fatal("invalid override accepted")
	}
	final, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(after, final) {
		t.Fatal("invalid override modified saved settings")
	}
}

func TestLoadConfigRecordsExplicitDeploymentPresence(t *testing.T) {
	t.Setenv("PUBLIC_ORIGIN", "https://changed.invalid")
	t.Setenv("VERIFY_INTERVAL", "off")
	t.Setenv("TRUSTED_PROXY_IP", "")
	t.Setenv("AUTH_PASSWORD", envPasswordFixture)
	t.Setenv("AUTH_HASH_FILE", "")
	cfg := LoadConfig()
	for _, key := range []string{"PUBLIC_ORIGIN", "VERIFY_INTERVAL", "TRUSTED_PROXY_IP", "AUTH_PASSWORD", "AUTH_HASH_FILE"} {
		if !cfg.deploymentOverrides[key] {
			t.Fatal("missing explicit variable presence", key)
		}
	}
	if cfg.VerifyInterval != 0 || cfg.TrustedProxyIP != "" || cfg.authPasswordHash == nil {
		t.Fatal("bad explicit value")
	}
}

func TestExplicitStoppedConfiguration(t *testing.T) {
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	path := filepath.Join(cfg.ConfigDir, archiveConfigName)
	before, e := os.ReadFile(path)
	catMust(t, e)
	bad := cfg
	bad.ListenAddr = "127.0.0.1:invalid-port"
	if e = configureLockedArchive(ctx, r, bad); e == nil {
		t.Fatal("invalid stopped configuration accepted")
	}
	after, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(before, after) {
		t.Fatal("invalid stopped configuration modified saved settings")
	}
	changed := cfg
	changed.PublicOrigin = "https://changed.invalid"
	changed.PollInterval = 2 * time.Minute
	catMust(t, configureLockedArchive(ctx, r, changed))
	catMust(t, r.Close())
	r, saved, e := openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.id != id || saved.PublicOrigin != changed.PublicOrigin || saved.PollInterval != changed.PollInterval {
		t.Fatal("explicit configuration did not persist independently of archive identity")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}

// Backups preserve the explicitly saved deployment configuration, even
// when the actual invocation uses a different management/credential mode.
func TestDeploymentOverlayBackupRestore(t *testing.T) {
	ctx := context.Background()
	for _, fileMode := range []bool{false, true} {
		name := "password"
		if fileMode {
			name = "file"
		}
		t.Run(name, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			r, _, e := openStartupArchive(ctx, cfg, false, true)
			catMust(t, e)
			id := r.id
			seedCatalogue(t, r.catalogue)
			catMust(t, r.Close())
			path := filepath.Join(cfg.ConfigDir, archiveConfigName)
			before, e := os.ReadFile(path)
			catMust(t, e)
			runtime := cfg
			runtime.ManagementMode = "basic"
			runtime.PublicOrigin = "https://podcairn.invalid"
			runtime.AuthUser = "test"
			runtime.TrustedProxyIP = "127.0.0.1"
			runtime.ListenAddr = "0.0.0.0:8080"
			runtime.deploymentOverrides = map[string]bool{"MANAGEMENT_MODE": true, "PUBLIC_ORIGIN": true, "AUTH_USER": true, "TRUSTED_PROXY_IP": true, "LISTEN_ADDR": true}
			if fileMode {
				runtime.AuthHashFile = filepath.Join(cfg.ConfigDir, "auth.hash")
				catMust(t, SetPasswordFile(runtime.AuthHashFile, strings.NewReader(envPasswordFixture+"\n")))
				runtime.deploymentOverrides["AUTH_HASH_FILE"] = true
			} else {
				hash, e := derivePasswordHash([]byte(envPasswordFixture))
				catMust(t, e)
				runtime.authPasswordHash = &hash
				runtime.deploymentOverrides["AUTH_PASSWORD"] = true
			}
			r, effective, e := openStartupArchive(ctx, runtime, false, false)
			catMust(t, e)
			catMust(t, r.Close())
			expectEnvironmentBasic(t, effective, envPasswordFixture, 200)
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, runtime, backup, false))
			saved, e := os.ReadFile(filepath.Join(backup, "config", archiveConfigName))
			catMust(t, e)
			if !bytes.Equal(saved, before) {
				t.Fatal("backup persisted runtime configuration")
			}
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, runtime)
				if fileMode {
					target.AuthHashFile = filepath.Join(target.ConfigDir, "auth.hash")
				}
				catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
				r, effective, e = openConfiguredArchive(ctx, target, false)
				catMust(t, e)
				if r.id != id {
					t.Fatal("restore changed archive identity")
				}
				catalogueCount(t, r.catalogue, "episodes", 1)
				catMust(t, r.Close())
				expectEnvironmentBasic(t, effective, envPasswordFixture, 200)
				saved, e = os.ReadFile(filepath.Join(target.ConfigDir, archiveConfigName))
				catMust(t, e)
				if !bytes.Equal(saved, before) {
					t.Fatal("restore persisted runtime configuration")
				}
				target.deploymentOverrides = nil
				target.authPasswordHash = nil
				r, effective, e = openStartupArchive(ctx, target, false, false)
				catMust(t, e)
				if effective.ManagementMode != "headless" || r.id != id {
					t.Fatal("removing overrides did not restore saved settings")
				}
				catMust(t, r.Close())
			}
		})
	}
}

func TestDeploymentOverlayRestoresSavedCredentialReference(t *testing.T) {
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	// Save a file-backed credential after provisioning, then select a
	// different environment credential for this invocation only.
	cfg.authPasswordHash = nil
	cfg.AuthHashFile = filepath.Join(cfg.ConfigDir, "auth.hash")
	catMust(t, SetPasswordFile(cfg.AuthHashFile, strings.NewReader(envPasswordFixture+"\n")))
	catMust(t, configureLockedArchive(ctx, r, cfg))
	catMust(t, r.Close())
	overlay := cfg
	overlay.AuthHashFile = ""
	hash, e := derivePasswordHash([]byte(envPasswordReplacement))
	catMust(t, e)
	overlay.authPasswordHash = &hash
	overlay.deploymentOverrides = map[string]bool{"AUTH_PASSWORD": true}
	r, effective, e := openStartupArchive(ctx, overlay, false, false)
	catMust(t, e)
	catMust(t, r.Close())
	expectEnvironmentBasic(t, effective, envPasswordReplacement, 200)
	expectEnvironmentBasic(t, effective, envPasswordFixture, 401)
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, overlay, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, overlay)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		r, effective, e = openConfiguredArchive(ctx, target, false)
		catMust(t, e)
		if r.id != id || effective.AuthHashFile != "" {
			t.Fatal("runtime credential or archive binding changed")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.Close())
		expectEnvironmentBasic(t, effective, envPasswordReplacement, 200)
		target.authPasswordHash = nil
		target.deploymentOverrides = nil
		r, effective, e = openStartupArchive(ctx, target, false, false)
		catMust(t, e)
		if effective.AuthHashFile != filepath.Join(target.ConfigDir, "auth.hash") || r.id != id {
			t.Fatal("saved credential was not remapped independently of the overlay")
		}
		catMust(t, r.Close())
		expectEnvironmentBasic(t, effective, envPasswordFixture, 200)
		expectEnvironmentBasic(t, effective, envPasswordReplacement, 401)
	}
}

func TestSupportedDeploymentConfigurationIdentity(t *testing.T) {
	ctx := context.Background()
	cfg := environmentBasicConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, archiveConfigName)
	data, e := os.ReadFile(path)
	catMust(t, e)
	if bytes.Contains(data, []byte("download_workers")) {
		t.Fatal("obsolete worker setting persisted")
	}
	var settings archiveConfigFile
	catMust(t, strictLegacyJSON(data, &settings))
	if settings.Version != archiveConfigVersion {
		t.Fatal("wrong configuration identity")
	}
	settings.Version = 1
	if _, e = checkedSettings(settings, cfg, id); e == nil {
		t.Fatal("provisional configuration accepted")
	}
	old := bytes.Replace(data, []byte(`"version": 2`), []byte(`"version": 1, "download_workers": 1`), 1)
	if bytes.Equal(old, data) || strictLegacyJSON(old, &settings) == nil {
		t.Fatal("obsolete configuration field accepted")
	}
}
