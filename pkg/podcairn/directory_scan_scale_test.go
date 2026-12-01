package podcairn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestCollisionScansBeyondHistoricalDirectoryLimit(t *testing.T) {
	if os.Getenv("PODCAIRN_DIRECTORY_STRESS") != "1" {
		t.Skip("opt-in large physical directory stress")
	}
	ctx := context.Background()
	dir := t.TempDir()
	for i := range maxDirectoryEntries + 1 {
		catMust(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("entry-%06d", i)), nil, 0600))
	}
	catMust(t, os.Mkdir(filepath.Join(dir, "Podcast"), 0700))
	d, e := openAbsoluteDir(dir)
	catMust(t, e)
	defer d.Close()
	catMust(t, checkFinalNames(ctx, d, "available.mp3", false))
	catMust(t, checkFolderName(ctx, d, "Podcast"))
	stage := legacyStage{parent: d}
	if stage.occupiedContext(ctx, "available.mp3") {
		t.Fatal("free name held solely by directory size")
	}
	catMust(t, os.WriteFile(filepath.Join(dir, "Available.MP3"), nil, 0600))
	if !errors.Is(checkFinalNames(ctx, d, "available.mp3", false), errOccupied) || !stage.occupiedContext(ctx, "available.mp3") {
		t.Fatal("case alias missed")
	}
	catMust(t, os.Mkdir(filepath.Join(dir, "PODCAST"), 0700))
	if e := checkFolderName(ctx, d, "Podcast"); e == nil {
		t.Fatal("folder alias missed")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(checkFinalNames(cancelled, d, "free.mp3", false), context.Canceled) || !stage.occupiedContext(cancelled, "free.mp3") {
		t.Fatal("cancellation ignored")
	}
}
