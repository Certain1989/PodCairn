package podcairn

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// moveTree copies a directory as an operator would, keeping modes. Every copy
// is a new file with a new identity.
func moveTree(t *testing.T, from, to string) {
	t.Helper()
	catMust(t, filepath.WalkDir(from, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(from, path)
		if e != nil {
			return e
		}
		target := filepath.Join(to, rel)
		info, e := d.Info()
		if e != nil {
			return e
		}
		if d.IsDir() {
			if e = os.MkdirAll(target, 0700); e != nil {
				return e
			}
			return os.Chmod(target, info.Mode().Perm())
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		if e = os.WriteFile(target, data, 0600); e != nil {
			return e
		}
		return os.Chmod(target, info.Mode().Perm())
	}))
}

// The backup folder in an otherwise empty config directory and a copy of the
// media directory are enough to continue an archive on a new installation.
func TestMoveArchiveWithBackupFolder(t *testing.T) {
	ctx := t.Context()
	r, cfg, f, id := snapshotRecoveryFixture(t, "private")
	record, e := r.settings.read(ctx)
	catMust(t, e)
	interval := "6h0m0s"
	_, e = r.settings.save(ctx, record.revision, map[string]*string{"VERIFY_INTERVAL": &interval}, nil)
	catMust(t, e)
	path := snapshotRecoveryCopy(t, r)
	catMust(t, r.Close())

	base := t.TempDir()
	next := cfg
	next.ConfigDir, next.MediaDir = privateTestDir(t, filepath.Join(base, "config")), filepath.Join(base, "media")
	moveTree(t, path, filepath.Join(next.ConfigDir, filepath.Base(path)))
	moveTree(t, cfg.MediaDir, next.MediaDir)
	// The marker next to the snapshots is easily copied along.
	catMust(t, os.WriteFile(filepath.Join(next.ConfigDir, snapshotOwnerFile), []byte("{}\n"), 0600))

	// A refused move changes nothing, so it can be corrected and repeated.
	audio, away := filepath.Join(next.MediaDir, f.Audio), filepath.Join(base, "away.mp3")
	catMust(t, os.Rename(audio, away))
	_, _, e = openStartupArchive(ctx, next, false, true)
	if !errors.Is(e, errSnapshotMediaMissing) || !strings.Contains(StartupDiagnostic(startupError("open", e)), "archived files are missing or changed") {
		t.Fatal("mismatching media admitted", e)
	}
	if entries, e := os.ReadDir(next.ConfigDir); e != nil || len(entries) != 2 {
		t.Fatal("refused move changed the config directory", entries, e)
	}
	catMust(t, os.Rename(away, audio))

	moved, effective, e := openStartupArchive(ctx, next, false, true)
	catMust(t, e)
	if moved.id != id || effective.VerifyInterval.String() != interval {
		t.Fatal("identity or saved settings lost", effective.VerifyInterval)
	}
	catMust(t, moved.catalogue.fullIntegrity(ctx))
	catMust(t, moved.catalogue.read(ctx, func(q *sql.Conn) error {
		var archived, active, stamped int
		if e := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE phase='archived'),(SELECT count(*) FROM podcasts WHERE paused=0),(SELECT count(*) FROM episodes WHERE final_stamp IS NOT NULL)`).Scan(&archived, &active, &stamped); e != nil {
			return e
		}
		if archived != 2 || active != 0 || stamped == 0 {
			t.Fatal("unexpected moved state", archived, active, stamped)
		}
		return nil
	}))
	catMust(t, moved.Close())
	// The next start is an ordinary one, with the folder still in place.
	again, _, e := openStartupArchive(ctx, next, false, false)
	catMust(t, e)
	catMust(t, again.Close())
	assertVisibleOwnedTree(t, next.ConfigDir)
	assertVisibleOwnedTree(t, next.MediaDir)
}

func TestMoveArchiveRefusals(t *testing.T) {
	ctx := t.Context()
	r, cfg, _, _ := snapshotRecoveryFixture(t, "private")
	path := snapshotRecoveryCopy(t, r)
	name := filepath.Base(path)
	catMust(t, r.Close())
	for _, scenario := range []string{"empty-media", "renamed", "two-folders", "incomplete", "foreign-file", "earlier-move", "newer-settings", "newer-catalogue", "older-catalogue", "locked"} {
		t.Run(scenario, func(t *testing.T) {
			base := t.TempDir()
			next := cfg
			next.ConfigDir, next.MediaDir = privateTestDir(t, filepath.Join(base, "config")), filepath.Join(base, "media")
			folder := filepath.Join(next.ConfigDir, name)
			moveTree(t, path, folder)
			if scenario == "empty-media" {
				privateTestDir(t, next.MediaDir)
			} else {
				moveTree(t, cfg.MediaDir, next.MediaDir)
			}
			switch scenario {
			case "renamed":
				catMust(t, os.Rename(folder, filepath.Join(next.ConfigDir, "snapshot-"+strings.Repeat("0", 32))))
			case "two-folders":
				moveTree(t, path, filepath.Join(next.ConfigDir, "snapshot-"+strings.Repeat("1", 32)))
			case "incomplete":
				catMust(t, os.Remove(filepath.Join(folder, settingsName)))
			case "earlier-move":
				catMust(t, os.WriteFile(filepath.Join(next.ConfigDir, restoreMarker), nil, 0600))
			case "newer-settings", "newer-catalogue", "older-catalogue":
				file := filepath.Join(folder, settingsName)
				if scenario != "newer-settings" {
					file = filepath.Join(folder, catalogueName)
				}
				b, e := os.ReadFile(file)
				catMust(t, e)
				version := uint32(99)
				if scenario == "older-catalogue" {
					version = 37
				}
				binary.BigEndian.PutUint32(b[60:], version) // PRAGMA user_version
				catMust(t, os.WriteFile(file, b, 0600))
			case "locked":
				catMust(t, os.Remove(filepath.Join(next.MediaDir, archivePrivate, archiveLock)))
			case "foreign-file":
				catMust(t, os.WriteFile(filepath.Join(next.ConfigDir, "notes"), nil, 0600))
			}
			before, e := os.ReadDir(next.ConfigDir)
			catMust(t, e)
			opened, _, e := openStartupArchive(ctx, next, false, true)
			if e == nil {
				opened.Close()
				t.Fatal("unsuitable move admitted")
			}
			var moved *movedArchiveError
			if !errors.As(e, &moved) || (scenario == "two-folders" || scenario == "foreign-file") != errors.Is(e, errPlacedSnapshot) {
				t.Fatalf("refusal is not explained: %v", e)
			}
			text := StartupDiagnostic(startupError("opening the archive", e))
			if want := map[string]string{"earlier-move": "was not finished here", "newer-settings": "settings in the backup are from another PodCairn version", "newer-catalogue": "newer PodCairn version", "older-catalogue": "with 2.0.0-beta.6 first", "locked": "a lock file there is missing"}[scenario]; !strings.Contains(text, want) || !strings.Contains(text, "leave it as it is and copy the backup folder") {
				t.Error(text)
			}
			after, e := os.ReadDir(next.ConfigDir)
			catMust(t, e)
			if len(before) != len(after) {
				t.Fatal("refused move changed the config directory")
			}
		})
	}
}
