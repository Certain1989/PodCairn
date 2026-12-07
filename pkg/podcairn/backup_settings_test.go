package podcairn

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBackupOptionalDirectoryReferences(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	settings := filepath.Join(cfg.ConfigDir, settingsName)
	before := mustReadForward(t, settings)
	foreign := []byte("synthetic unrelated archive file")
	catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, "foreign-file"), foreign, 0600))
	external := t.TempDir()
	key := filepath.Join(external, "key")
	secret := filepath.Join(external, "secret")
	keyBytes := []byte("synthetic-directory-key-for-backup-test")
	secretBytes := []byte("synthetic-directory-secret-for-backup-test")
	catMust(t, os.WriteFile(key, keyBytes, 0600))
	catMust(t, os.WriteFile(secret, secretBytes, 0600))
	invalid := filepath.Join(external, "invalid")
	catMust(t, os.WriteFile(invalid, []byte("not a directory credential"), 0600))
	for _, tc := range []struct {
		name, key, secret string
		valid             bool
	}{
		{"absent-media", filepath.Join(cfg.MediaDir, "missing-key"), filepath.Join(cfg.MediaDir, "missing-secret"), false},
		{"absent-config", filepath.Join(cfg.ConfigDir, "missing", "key"), filepath.Join(cfg.ConfigDir, "missing-secret"), false},
		{"invalid-external", "relative-key", invalid, false},
		{"valid-external", key, secret, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cfg
			candidate.DirectoryIndexKeyFile, candidate.DirectoryIndexSecretFile = tc.key, tc.secret
			if (newDirectoryLookup(candidate) != nil) != tc.valid {
				t.Fatal("unexpected optional provider admission")
			}
			r, _, err := openConfiguredArchive(ctx, candidate, false)
			catMust(t, err)
			catMust(t, r.Close())
			bundle := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
			catMust(t, backupArchive(ctx, candidate, bundle, false))
			assertUpgradeBytes(t, settings, before)
			d, err := openAbsoluteDir(bundle)
			catMust(t, err)
			m, err := readBackup(ctx, d)
			catMust(t, err)
			defer m.close()
			catMust(t, d.Close())
			for _, ref := range []struct {
				name, path string
				data       []byte
			}{{"DIRECTORY_PODCAST_INDEX_KEY_FILE", tc.key, keyBytes}, {"DIRECTORY_PODCAST_INDEX_SECRET_FILE", tc.secret, secretBytes}} {
				if !slices.Contains(m.Bootstrap.Inputs, ref.name) {
					t.Fatal("configured optional input not recorded")
				}
				got, present := m.Bootstrap.References[ref.name]
				if present != tc.valid || present && (got.Path != ref.path || !got.External || got.SHA256 != catalogueDigest(ref.data)) {
					t.Fatal("incorrect optional reference evidence")
				}
			}
			assertNoCredentials := func(root string) {
				t.Helper()
				catMust(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
					if err != nil || entry.IsDir() {
						return err
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					if bytes.Contains(raw, keyBytes) || bytes.Contains(raw, secretBytes) {
						t.Fatal("external directory credential included in archive")
					}
					return nil
				}))
			}
			assertNoCredentials(bundle)
			assertUpgradeBytes(t, filepath.Join(bundle, "media", "foreign-file"), foreign)
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, cfg)
				catMust(t, restoreArchiveMode(ctx, target, bundle, false, logical))
				assertNoCredentials(target.ConfigDir)
				assertNoCredentials(target.MediaDir)
				assertUpgradeBytes(t, filepath.Join(target.MediaDir, "foreign-file"), foreign)
				restored, _, err := openConfiguredArchive(ctx, target, false)
				catMust(t, err)
				catalogueCount(t, restored.catalogue, "episodes", 1)
				catMust(t, restored.Close())
			}
		})
	}
}

func TestBackupRefusesOccupiedDirectoryReferences(t *testing.T) {
	ctx := t.Context()
	for _, root := range []string{"config", "media"} {
		for _, kind := range []string{"file", "dangling-link", "linked-parent", "non-directory-parent"} {
			t.Run(root+"/"+kind, func(t *testing.T) {
				cfg := emptyStartupConfig(t)
				r, _, err := openStartupArchive(ctx, cfg, false, true)
				catMust(t, err)
				seedCatalogue(t, r.catalogue)
				catMust(t, r.Close())
				path := filepath.Join(filepath.Dir(cfg.ConfigDir), root, "credential")
				data := []byte("synthetic-directory-secret-occupant")
				switch kind {
				case "file", "non-directory-parent":
					catMust(t, os.WriteFile(path, data, 0600))
				case "dangling-link", "linked-parent":
					catMust(t, os.Symlink(filepath.Join(t.TempDir(), "absent"), path))
				}
				cfg.DirectoryIndexKeyFile = path
				if kind == "linked-parent" || kind == "non-directory-parent" {
					cfg.DirectoryIndexKeyFile = filepath.Join(path, "missing")
				}
				if newDirectoryLookup(cfg) != nil {
					t.Fatal("in-root directory credential accepted")
				}
				settings := filepath.Join(cfg.ConfigDir, settingsName)
				before := mustReadForward(t, settings)
				bundle := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
				if err := backupArchive(ctx, cfg, bundle, false); !errors.Is(err, errManagementConfig) {
					t.Fatalf("unsafe directory reference backup: %v", err)
				}
				assertEmptyStartupDir(t, bundle)
				assertUpgradeBytes(t, settings, before)
				if kind == "file" || kind == "non-directory-parent" {
					assertUpgradeBytes(t, path, data)
				} else if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatal("unsafe link removed or changed")
				}
			})
		}
	}
}

func TestBackupDirectoryReferenceAppearsInInventory(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	defer r.Close()
	cfg.DirectoryIndexKeyFile = filepath.Join(cfg.MediaDir, "appearing-key")
	r.configuration.DirectoryIndexKeyFile = cfg.DirectoryIndexKeyFile
	_, err = collectBootstrapEvidence(r)
	catMust(t, err)
	// Simulate an occupant appearing between absence proof and inventory.
	catMust(t, os.WriteFile(cfg.DirectoryIndexKeyFile, []byte("synthetic-directory-secret"), 0600))
	inv, err := inventoryTree(ctx, r.media)
	catMust(t, err)
	defer inv.close()
	if err := verifyAbsentDirectoryReferences(ctx, cfg, map[string]treeInventory{"media": inv}); !errors.Is(err, errManagementConfig) {
		t.Fatalf("occupied inventory admitted: %v", err)
	}
}
