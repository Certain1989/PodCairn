package podcairn

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A deterministic refusal must not consume even a valid native cold journal.
// A corrected retry must still recover and use the exact saved preferences.
func TestSettingsRecoveryAdmission(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"catalogue-binding", "media-mode", "requested-profile", "wrong-command-target", "stale-command", "invalid-command", "backup-overlap", "backup-occupied", "backup-missing", "management-mode", "management-tls", "management-listener"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			r, _, err := openStartupArchive(ctx, cfg, false, true)
			catMust(t, err)
			id := r.id
			before, err := r.settings.read(ctx)
			catMust(t, err)
			catMust(t, r.Close())
			path := filepath.Join(cfg.ConfigDir, settingsName)
			db := mustReadForward(t, path)
			journal := path + "-journal"
			catMust(t, os.WriteFile(journal, nil, 0600))
			cataloguePath := filepath.Join(cfg.ConfigDir, catalogueName)
			originalCatalogue := mustReadForward(t, cataloguePath)
			bad := cfg
			var refuse func() error
			restore := func() {}
			switch scenario {
			case "catalogue-binding":
				other := emptyStartupConfig(t)
				otherRoot, _, e := openStartupArchive(ctx, other, false, true)
				catMust(t, e)
				if otherRoot.id == id {
					t.Fatal("fixture binding collision")
				}
				catMust(t, otherRoot.Close())
				catMust(t, os.WriteFile(cataloguePath, mustReadForward(t, filepath.Join(other.ConfigDir, catalogueName)), 0600))
				restore = func() { catMust(t, os.WriteFile(cataloguePath, originalCatalogue, 0600)) }
			case "media-mode":
				catMust(t, os.Chmod(cfg.MediaDir, 0700))
				restore = func() { catMust(t, os.Chmod(cfg.MediaDir, 0750)) }
			case "requested-profile":
				bad.MediaPermissionProfile = "private"
				bad.MediaReaderGID = ""
			case "wrong-command-target", "stale-command", "invalid-command":
				target, revision := id, before.revision
				field, value := "POLL_INTERVAL", "3m"
				if scenario == "wrong-command-target" {
					target = strings.Repeat("a", 32)
					if target == id {
						target = strings.Repeat("b", 32)
					}
				}
				if scenario == "stale-command" {
					revision = strings.Repeat("a", 32)
					if revision == before.revision {
						revision = strings.Repeat("b", 32)
					}
				}
				if scenario == "invalid-command" {
					field = "UNKNOWN_FIELD"
				}
				raw, e := json.Marshal(settingsCommand{ArchiveID: target, Revision: revision, Values: map[string]*string{field: &value}})
				catMust(t, e)
				refuse = func() error { return runConfigure(ctx, bad, "patch", bytes.NewReader(raw), &bytes.Buffer{}, false) }
			case "backup-overlap", "backup-occupied", "backup-missing":
				dest := cfg.ConfigDir
				if scenario == "backup-occupied" {
					dest = t.TempDir()
					catMust(t, os.Chmod(dest, 0700))
					catMust(t, os.WriteFile(filepath.Join(dest, "foreign"), []byte("preserve"), 0600))
				}
				if scenario == "backup-missing" {
					dest = filepath.Join(t.TempDir(), "absent")
				}
				refuse = func() error { return backupArchive(ctx, bad, dest, false) }
				if scenario == "backup-occupied" {
					restore = func() { assertUpgradeBytes(t, filepath.Join(dest, "foreign"), []byte("preserve")) }
				}
			case "management-mode":
				bad.ManagementMode = "invalid"
			case "management-tls", "management-listener":
				bootstrap := environmentBasicConfig(t)
				bad.ManagementMode, bad.PublicOrigin, bad.AuthUser, bad.authPasswordHash = bootstrap.ManagementMode, bootstrap.PublicOrigin, bootstrap.AuthUser, bootstrap.authPasswordHash
				bad.TrustedProxyIP = ""
				bad.TLSCertFile, bad.TLSKeyFile = startupTLSFixture(t)
				if scenario == "management-tls" {
					bad.TLSCertFile = filepath.Join(t.TempDir(), "missing.pem")
				}
				if scenario == "management-listener" {
					bad.ListenAddr = "127.0.0.1:65536"
				}
			}
			if refuse == nil {
				refuse = func() error {
					opened, _, e := openRuntimeArchive(ctx, bad, false)
					if opened != nil {
						catMust(t, opened.Close())
					}
					return e
				}
			}
			if e := refuse(); e == nil {
				t.Fatal("invalid admission succeeded")
			}
			assertUpgradeBytes(t, path, db)
			assertUpgradeBytes(t, journal, nil)
			if _, e := os.Stat(filepath.Join(cfg.ConfigDir, settingsRecoveryScratch)); !errors.Is(e, os.ErrNotExist) {
				t.Fatalf("predictable refusal left scratch: %v", e)
			}
			restore()
			r, _, err = openRuntimeArchive(ctx, cfg, false)
			catMust(t, err)
			after, err := r.settings.read(ctx)
			catMust(t, err)
			if after.revision != before.revision || r.id != id || pathExistsAt(r.config, settingsName+"-journal") {
				t.Fatal("corrected retry did not recover original state")
			}
			catMust(t, r.Close())
		})
	}
}
