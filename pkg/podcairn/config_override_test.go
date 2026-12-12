package podcairn

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExplicitDeploymentOverridesAreTransientAndFailClosed(t *testing.T) {
	ctx := t.Context()
	cfg := environmentBasicConfig(t)
	cfg.preferenceOverrides = nil
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	initial, err := r.settings.read(ctx)
	catMust(t, err)
	saved := "2m"
	rec, err := r.settings.save(ctx, initial.revision, map[string]*string{"POLL_INTERVAL": &saved}, nil)
	catMust(t, err)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, settingsName)
	before := mustReadForward(t, path)
	changed := cfg
	changed.PublicOrigin = "https://changed.invalid"
	changed.preferenceOverrides = preferenceValues{"POLL_INTERVAL": "3m", "VERIFY_INTERVAL": "24h", "LOG_FORMAT": "json"}
	r, effective, err := openStartupArchive(ctx, changed, false, false)
	catMust(t, err)
	if r.id != id || effective.PublicOrigin != changed.PublicOrigin || effective.PollInterval != 3*time.Minute || effective.VerifyInterval != 24*time.Hour || effective.LogFormat != "json" || effective.settingsRevision != rec.revision {
		t.Fatal("wrong effective vector")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	assertUpgradeBytes(t, path, before)
	r, effective, err = openConfiguredArchive(ctx, cfg, false)
	catMust(t, err)
	if effective.PollInterval != 2*time.Minute || effective.LogFormat != "text" {
		t.Fatal("saved fallback lost")
	}
	catMust(t, r.Close())
	bad := changed
	bad.PublicOrigin = "http://invalid.invalid"
	if r, _, err = openStartupArchive(ctx, bad, false, false); err == nil {
		r.Close()
		t.Fatal("invalid bootstrap admitted")
	}
	assertUpgradeBytes(t, path, before)
	bad = changed
	bad.preferenceOverrides = preferenceValues{"RSS_MAX_REQUESTS": "1"}
	if r, _, err = openStartupArchive(ctx, bad, false, false); err == nil {
		r.Close()
		t.Fatal("invalid vector admitted")
	}
	assertUpgradeBytes(t, path, before)
}

func TestLoadConfigRecordsExplicitDeploymentPresence(t *testing.T) {
	t.Setenv("PUBLIC_ORIGIN", "https://changed.invalid")
	t.Setenv("VERIFY_INTERVAL", "off")
	t.Setenv("TRUSTED_PROXY_IP", "")
	t.Setenv("AUTH_PASSWORD", envPasswordFixture)
	t.Setenv("AUTH_HASH_FILE", "")
	cfg := LoadConfig()
	if cfg.preferenceOverrides["VERIFY_INTERVAL"] != "off" || cfg.VerifyInterval != 0 || cfg.TrustedProxyIP != "" || cfg.authPasswordHash == nil {
		t.Fatal("explicit value lost")
	}
}

func TestExplicitStoppedConfiguration(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	var output bytes.Buffer
	invoke := func(action, body string) error {
		output.Reset()
		return runConfigure(ctx, cfg, action, strings.NewReader(body), &output, false)
	}
	catMust(t, invoke("list", ""))
	var initial settingsStatus
	catMust(t, json.Unmarshal(output.Bytes(), &initial))
	if initial.ArchiveID != id {
		t.Fatal("wrong binding")
	}
	cmd := `{"archive_id":"` + id + `","revision":"` + initial.Revision + `","values":{"POLL_INTERVAL":"2m"}}`
	catMust(t, invoke("patch", cmd))
	var changed settingsStatus
	catMust(t, json.Unmarshal(output.Bytes(), &changed))
	if changed.Effective["POLL_INTERVAL"] != "2m0s" || changed.Revision == initial.Revision {
		t.Fatal("patch not saved")
	}
	if invoke("patch", cmd) == nil {
		t.Fatal("stale patch admitted")
	}
	cfg.preferenceOverrides = preferenceValues{"POLL_INTERVAL": "3m"}
	if invoke("reset", `{"archive_id":"`+id+`","revision":"`+changed.Revision+`","fields":["POLL_INTERVAL"]}`) == nil {
		t.Fatal("locked reset admitted")
	}
	cfg.preferenceOverrides = nil
	catMust(t, invoke("reset", `{"archive_id":"`+id+`","revision":"`+changed.Revision+`","fields":["POLL_INTERVAL"]}`))
	r, effective, err := openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	if effective.PollInterval != time.Hour {
		t.Fatal("reset not applied")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
}

func TestDeploymentOverlayBackupRestore(t *testing.T) {
	ctx := t.Context()
	cfg := environmentBasicConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	rec, err := r.settings.read(ctx)
	catMust(t, err)
	value := "2m"
	_, err = r.settings.save(ctx, rec.revision, map[string]*string{"POLL_INTERVAL": &value}, nil)
	catMust(t, err)
	catMust(t, r.Close())
	cfg.preferenceOverrides = preferenceValues{"POLL_INTERVAL": "3m"}
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	source := mustReadForward(t, filepath.Join(backup, "config", settingsName))
	if bytes.Contains(source, []byte(envPasswordFixture)) {
		t.Fatal("credential in store")
	}
	for _, logical := range []bool{false, true} {
		for _, reuse := range []bool{false, true} {
			target := emptyRestoreTargets(t, cfg)
			target.preferenceOverrides = nil
			catMust(t, restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, reuseLocalSettings: reuse}, nil))
			r, effective, err := openConfiguredArchive(ctx, target, false)
			catMust(t, err)
			want := time.Hour
			if reuse {
				want = 2 * time.Minute
			}
			if r.id != id || effective.PollInterval != want {
				t.Fatal("wrong destination preferences")
			}
			catalogueCount(t, r.catalogue, "episodes", 1)
			review, err := readRestoreReview(ctx, r)
			catMust(t, err)
			if review.Uncertain || review.Pending || !hasReviewTask(review, "subscriptions", "operator-choice", 1) {
				t.Fatalf("reuse review: %+v", review)
			}
			catMust(t, r.Close())
			assertUpgradeBytes(t, filepath.Join(backup, "config", settingsName), source)
		}
	}
}

func TestSupportedDeploymentConfigurationIdentity(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, settingsName)
	catMust(t, os.WriteFile(path, []byte("synthetic broken settings"), 0600))
	before := mustReadForward(t, path)
	if r, _, err = openStartupArchive(ctx, cfg, false, false); err == nil {
		r.Close()
		t.Fatal("corruption admitted")
	}
	catMust(t, recoverLocalDefaults(ctx, stoppedSettingsConfig(cfg), id, false))
	entries, err := os.ReadDir(cfg.ConfigDir)
	catMust(t, err)
	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "settings-preserved-") {
			assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, e.Name(), settingsName), before)
			found = true
		}
	}
	if !found {
		t.Fatal("lost recovery evidence")
	}
	r, _, err = openStartupArchive(ctx, cfg, false, false)
	catMust(t, err)
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
}
