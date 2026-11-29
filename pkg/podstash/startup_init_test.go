package podstash

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func emptyStartupConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	cfg := Config{ConfigDir: filepath.Join(root, "config"), MediaDir: filepath.Join(root, "media"), ManagementMode: "headless", ListenAddr: "127.0.0.1:8080", PollInterval: time.Hour, DownloadWorkers: 2, LogFormat: "json"}
	catMust(t, os.Mkdir(cfg.ConfigDir, 0700))
	catMust(t, os.Mkdir(cfg.MediaDir, 0750))
	return cfg
}

func assertEmptyStartupDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	catMust(t, err)
	if len(entries) != 0 {
		t.Fatal("unexpected initialization state")
	}
}

func TestStartupInitializationOptIn(t *testing.T) {
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	if r, _, err := openStartupArchive(ctx, cfg, false, false); err == nil {
		_ = r.Close()
		t.Fatal("ordinary startup provisioned empty roots")
	}
	assertEmptyStartupDir(t, cfg.ConfigDir)
	assertEmptyStartupDir(t, cfg.MediaDir)
	if r, _, err := openStartupArchive(ctx, cfg, true, true); err == nil {
		_ = r.Close()
		t.Fatal("unqualified directories accepted")
	}
	assertEmptyStartupDir(t, cfg.ConfigDir)
	assertEmptyStartupDir(t, cfg.MediaDir)
	r, saved, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	defer r.Close()
	if !validRootBinding(r.id) || saved.ManagementMode != "headless" || saved.LogFormat != "json" {
		t.Fatal("invalid initialized configuration")
	}
	id := r.id
	seedCatalogue(t, r.catalogue)
	if second, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
		_ = second.Close()
		t.Fatal("second writer accepted")
	}
	catMust(t, r.Close())
	settingsPath := filepath.Join(cfg.ConfigDir, archiveConfigName)
	before, err := os.ReadFile(settingsPath)
	catMust(t, err)
	cfg.PollInterval = 2 * time.Hour
	cfg.LogFormat = "text"
	cfg.ManagementMode = "basic" // no new credentials; existing saved settings must win.
	for _, optIn := range []bool{true, false, true} {
		r, saved, err := openStartupArchive(ctx, cfg, false, optIn)
		catMust(t, err)
		if r.id != id || saved.PollInterval != time.Hour || saved.LogFormat != "json" || saved.ManagementMode != "headless" {
			_ = r.Close()
			t.Fatal("existing binding or saved settings changed")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.Close())
	}
	after, err := os.ReadFile(settingsPath)
	catMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("saved configuration rewritten")
	}
}

func TestStartupInitializationRefusesUnsafeRoots(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"occupied-config", "occupied-media", "occupied-both", "missing", "alias", "nested", "symlink", "invalid-config"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			originalConfig, originalMedia := cfg.ConfigDir, cfg.MediaDir
			files := map[string][]byte{}
			switch scenario {
			case "occupied-config", "occupied-media", "occupied-both":
				if scenario != "occupied-media" {
					files[filepath.Join(cfg.ConfigDir, "unknown")] = []byte("existing private data")
				}
				if scenario != "occupied-config" {
					files[filepath.Join(cfg.MediaDir, "unknown.mp3")] = []byte("existing media")
				}
			case "missing":
				cfg.MediaDir = filepath.Join(filepath.Dir(cfg.MediaDir), "missing")
			case "alias":
				cfg.MediaDir = cfg.ConfigDir
			case "nested":
				cfg.MediaDir = filepath.Join(cfg.ConfigDir, "nested")
				catMust(t, os.Mkdir(cfg.MediaDir, 0700))
			case "symlink":
				cfg.MediaDir = filepath.Join(filepath.Dir(cfg.MediaDir), "link")
				catMust(t, os.Symlink(originalMedia, cfg.MediaDir))
			case "invalid-config":
				cfg.ManagementMode = "basic"
			}
			for name, data := range files {
				catMust(t, os.WriteFile(name, data, 0600))
			}
			if r, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
				_ = r.Close()
				t.Fatal("unsafe provisioning accepted")
			}
			for name, want := range files {
				got, err := os.ReadFile(name)
				catMust(t, err)
				if !bytes.Equal(want, got) {
					t.Fatal("existing bytes modified")
				}
			}
			for _, root := range []string{originalConfig, originalMedia} {
				entries, err := os.ReadDir(root)
				catMust(t, err)
				for _, entry := range entries {
					if _, ok := files[filepath.Join(root, entry.Name())]; !ok && !(scenario == "nested" && root == originalConfig && entry.Name() == "nested") {
						t.Fatal("unexpected state created")
					}
				}
			}
		})
	}
}

func TestStartupInitializationRefusesIncompleteArchive(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"missing-config", "missing-catalogue", "missing-sentinel", "wrong-sentinel", "restore-marker", "empty-other-media", "empty-other-config"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			r, _, err := openStartupArchive(ctx, cfg, false, true)
			catMust(t, err)
			catMust(t, r.Close())
			var absent string
			switch scenario {
			case "missing-config":
				absent = filepath.Join(cfg.ConfigDir, archiveConfigName)
			case "missing-catalogue":
				absent = filepath.Join(cfg.ConfigDir, catalogueName)
			case "missing-sentinel":
				absent = filepath.Join(cfg.MediaDir, archivePrivate, archiveSentinel)
			case "wrong-sentinel":
				catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, archivePrivate, archiveSentinel), []byte("11111111111111111111111111111111\n"), 0600))
			case "restore-marker":
				catMust(t, os.WriteFile(filepath.Join(cfg.ConfigDir, restoreMarker), []byte("pending"), 0600))
			case "empty-other-media":
				cfg.MediaDir = t.TempDir()
			case "empty-other-config":
				cfg.ConfigDir = t.TempDir()
			}
			if absent != "" {
				catMust(t, os.Remove(absent))
			}
			for i := 0; i < 2; i++ {
				if r, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
					_ = r.Close()
					t.Fatal("incomplete archive adopted or recreated")
				}
			}
			if absent != "" {
				if _, err := os.Lstat(absent); !os.IsNotExist(err) {
					t.Fatal("missing state recreated")
				}
			}
			if scenario == "empty-other-media" {
				assertEmptyStartupDir(t, cfg.MediaDir)
			}
			if scenario == "empty-other-config" {
				assertEmptyStartupDir(t, cfg.ConfigDir)
			}
		})
	}
}

func TestStartupInitializationConcurrent(t *testing.T) {
	cfg := emptyStartupConfig(t)
	start := make(chan struct{})
	results := make(chan *archiveRoots, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			<-start
			r, _, err := openStartupArchive(context.Background(), cfg, false, true)
			if err != nil {
				results <- nil
				return
			}
			results <- r
		})
	}
	close(start)
	wg.Wait()
	close(results)
	count := 0
	for r := range results {
		if r != nil {
			count++
			defer r.Close()
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one initialized writer, got %d", count)
	}
}
