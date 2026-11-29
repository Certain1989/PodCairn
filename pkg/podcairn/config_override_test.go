package podcairn

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExplicitDeploymentOverridesPersistAndFailClosed(t *testing.T) {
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
	changed.DownloadWorkers = 1
	changed.deploymentOverrides = map[string]bool{"PUBLIC_ORIGIN": true, "TRUSTED_PROXY_HOST": true, "POLL_INTERVAL": true, "VERIFY_INTERVAL": true, "LOG_FORMAT": true, "DOWNLOAD_WORKERS": true}
	r, saved, e := openStartupArchive(ctx, changed, false, false)
	catMust(t, e)
	if r.id != id || saved.PublicOrigin != changed.PublicOrigin || saved.TrustedProxyHost != changed.TrustedProxyHost || saved.TrustedProxyIP != "" || saved.PollInterval != 3*time.Minute || saved.VerifyInterval != 24*time.Hour || saved.LogFormat != "json" || saved.DownloadWorkers != 1 {
		t.Fatal("explicit overrides not applied")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	after, e := os.ReadFile(path)
	catMust(t, e)
	if bytes.Equal(before, after) || bytes.Contains(after, []byte(envPasswordFixture)) {
		t.Fatal("invalid persisted settings")
	}
	fallback := cfg
	fallback.deploymentOverrides = nil
	r, saved, e = openStartupArchive(ctx, fallback, false, false)
	catMust(t, e)
	if saved.PublicOrigin != changed.PublicOrigin || saved.TrustedProxyHost != changed.TrustedProxyHost {
		t.Fatal("omitted values did not use new saved fallback")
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
