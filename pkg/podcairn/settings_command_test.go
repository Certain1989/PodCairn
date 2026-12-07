package podcairn

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
