package podcairn

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveInventoryBeyondHistoricalLimits(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	t.Setenv("SQLITE_TMPDIR", config)
	dir := filepath.Join(media, "Example", strings.Repeat("a", 220), strings.Repeat("b", 220))
	catMust(t, os.MkdirAll(dir, 0750))
	count := 40
	if os.Getenv("PODCAIRN_INVENTORY_STRESS") == "1" {
		count = 100001
	}
	basename := func(i int) string { return fmt.Sprintf("%s-%06d.dat", strings.Repeat("c", 180), i) }
	for i := range count {
		catMust(t, os.WriteFile(filepath.Join(dir, basename(i)), nil, 0640))
	}
	catMust(t, os.Link(filepath.Join(dir, basename(0)), filepath.Join(dir, "hardlink")))
	catMust(t, os.Symlink(basename(1), filepath.Join(dir, "symlink")))
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	st, e := os.Stat(filepath.Join(backup, backupManifestName))
	catMust(t, e)
	t.Logf("actual files=%d manifest=%d bytes", count, st.Size())
	if count > 100000 && st.Size() <= 64<<20 {
		t.Fatal("manifest did not cross former bound")
	}
	target := emptyRestoreTargets(t, cfg)
	catMust(t, restoreArchive(ctx, target, backup, false))
	restored := filepath.Join(target.MediaDir, "Example", strings.Repeat("a", 220), strings.Repeat("b", 220))
	f, e := os.Open(restored)
	catMust(t, e)
	defer f.Close()
	var n int
	for {
		names, e := f.Readdirnames(256)
		n += len(names)
		if len(names) == 0 {
			break
		}
		if e != nil && len(names) == 256 {
			t.Fatal(e)
		}
	}
	if n != count+2 {
		t.Fatalf("restored %d names, want %d", n, count+2)
	}
	a, e := os.Stat(filepath.Join(restored, basename(0)))
	catMust(t, e)
	b, e := os.Stat(filepath.Join(restored, "hardlink"))
	catMust(t, e)
	if !os.SameFile(a, b) {
		t.Fatal("hardlink topology lost")
	}
	link, e := os.Readlink(filepath.Join(restored, "symlink"))
	catMust(t, e)
	if link != basename(1) {
		t.Fatal("symlink text lost")
	}
	root, e := openAbsoluteDir(media)
	catMust(t, e)
	defer root.Close()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if inv, e := inventoryTree(cancelled, root); e == nil {
		inv.close()
		t.Fatal("cancelled inventory succeeded")
	}
	outside := filepath.Join(t.TempDir(), "outside")
	catMust(t, os.Link(filepath.Join(dir, basename(0)), outside))
	if inv, e := inventoryTree(ctx, root); e == nil {
		inv.close()
		t.Fatal("out-of-tree hardlink accepted")
	}
}
