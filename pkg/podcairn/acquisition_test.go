package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

const testFinalName = "undated-example.mp3"

func seedAcquisition(t *testing.T, r *archiveRoots, media string) string {
	t.Helper()
	seedCatalogue(t, r.catalogue)
	// These are pre-existing, correctly provisioned archive objects, not a
	// test of umask-dependent filesystem creation. Set the bound profile
	// explicitly on the fresh synthetic fixtures.
	folder := filepath.Join(media, "Example")
	dirMode, fileMode := os.FileMode(r.permissions.dirMode()), os.FileMode(r.permissions.fileMode(false))
	catMust(t, os.Mkdir(folder, dirMode))
	catMust(t, os.Chmod(folder, dirMode))
	historical := filepath.Join(folder, "historical.mp3")
	catMust(t, os.WriteFile(historical, []byte("historical bytes"), fileMode))
	catMust(t, os.Chmod(historical, fileMode))
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE episodes SET current_locator='https://example.invalid/audio',locator_source_generation=0`)
		return err
	}))
	id, err := beginAcquisition(t.Context(), r.catalogue, testEpisodeID, 0, 0)
	catMust(t, err)
	return id
}

func syntheticPrepared(t *testing.T, r *archiveRoots, id string) []byte {
	t.Helper()
	f, err := createAcquisitionStage(t.Context(), r, id)
	catMust(t, err)
	data := []byte("synthetic prepared bytes") // publication protocol fixture, not a media qualification test
	_, err = f.Write(data)
	catMust(t, err)
	catMust(t, f.Close())
	catMust(t, prepareQualifiedAcquisition(t.Context(), r, id, testFinalName, catalogueDigest(data), mediaForFormat("mp3"), nil))
	return data
}

func acquisitionState(t *testing.T, r *archiveRoots) (string, string) {
	t.Helper()
	var phase, hash string
	catMust(t, r.catalogue.read(t.Context(), func(c *sql.Conn) error {
		return c.QueryRowContext(t.Context(), `SELECT phase,coalesce(final_sha256,'') FROM episodes WHERE episode_id=?`, testEpisodeID).Scan(&phase, &hash)
	}))
	return phase, hash
}

func TestAcquisitionPublicationRestarts(t *testing.T) {
	steps := []string{"before-link", "after-link", "before-target-sync", "after-target-sync", "before-archive-commit", "after-archive-commit", "before-stage-unlink", "after-stage-unlink", "before-stage-sync", "after-stage-sync", "before-cleanup-commit", "after-cleanup-commit"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			injected := errors.New("synthetic interruption")
			hit := false
			err := finishAcquisition(ctx, r, id, func(s string) error {
				if s == step {
					hit = true
					return injected
				}
				return nil
			})
			if !hit || !errors.Is(err, injected) {
				t.Fatalf("fault not reached: %v", err)
			}
			catMust(t, r.Close())
			for range 2 {
				reopened, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, reopened))
				phase, hash := acquisitionState(t, reopened)
				if phase != "archived" || hash != catalogueDigest(data) {
					t.Fatalf("state %q hash %q", phase, hash)
				}
				catalogueCount(t, reopened.catalogue, "intents", 0)
				catalogueCount(t, reopened.catalogue, "path_claims", 1)
				actual, e := os.ReadFile(filepath.Join(media, "Example", testFinalName))
				catMust(t, e)
				if !bytes.Equal(actual, data) {
					t.Fatal("changed final")
				}
				historic, e := os.ReadFile(filepath.Join(media, "Example", "historical.mp3"))
				catMust(t, e)
				if string(historic) != "historical bytes" {
					t.Fatal("changed historical media")
				}
				es, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
				catMust(t, e)
				if len(es) != 0 {
					t.Fatal("stage remains")
				}
				catMust(t, reopened.Close())
			}
		})
	}
}

func TestAcquisitionForeignEqualBytesHeld(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	// Retain the original inode elsewhere to prevent inode reuse in fixture.
	stage := filepath.Join(media, archivePrivate, archiveStaging, v.stage)
	catMust(t, os.Rename(stage, stage+".saved"))
	final := filepath.Join(media, "Example", testFinalName)
	catMust(t, os.WriteFile(final, data, 0640))
	catMust(t, r.Close())
	for range 2 {
		reopened, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, reopened))
		phase, hash := acquisitionState(t, reopened)
		if phase != "held" || hash != "" {
			t.Fatal("foreign bytes adopted")
		}
		catalogueCount(t, reopened.catalogue, "intents", 1)
		got, e := os.ReadFile(final)
		catMust(t, e)
		if !bytes.Equal(data, got) {
			t.Fatal("foreign bytes changed")
		}
		catMust(t, reopened.Close())
	}
}

func TestAcquisitionPartialOwnership(t *testing.T) {
	for _, owned := range []bool{true, false} {
		t.Run(map[bool]string{true: "owned", false: "unknown"}[owned], func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
			catMust(t, e)
			stage := filepath.Join(media, archivePrivate, archiveStaging, v.stage)
			if owned {
				f, e := createAcquisitionStage(ctx, r, id)
				catMust(t, e)
				_, e = f.Write([]byte("partial"))
				catMust(t, e)
				catMust(t, f.Close())
			} else {
				catMust(t, os.WriteFile(stage, []byte("unknown"), 0600))
			}
			catMust(t, r.Close())
			for range 2 {
				reopened, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, reopened))
				phase, _ := acquisitionState(t, reopened)
				if owned {
					if phase != "pending" {
						t.Fatal(phase)
					}
					if _, e = os.Stat(stage); !os.IsNotExist(e) {
						t.Fatal("owned partial not removed")
					}
				} else {
					if phase != "held" {
						t.Fatal(phase)
					}
					b, e := os.ReadFile(stage)
					catMust(t, e)
					if string(b) != "unknown" {
						t.Fatal("unknown changed")
					}
				}
				catMust(t, reopened.Close())
			}
		})
	}
}

func TestAcquisitionKilledHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_KILL") != "1" {
		return
	}
	ctx := t.Context()
	r, e := acquireArchiveRoots(ctx, os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	e = finishAcquisition(ctx, r, os.Getenv("PODCAIRN_TEST_INTENT"), func(s string) error {
		if s == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatalf("kill point not reached: %v", e)
}
func TestAcquisitionProcessKill(t *testing.T) {
	for _, step := range []string{"before-link", "after-link", "after-target-sync", "after-archive-commit", "after-stage-unlink", "after-stage-sync"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			catMust(t, r.Close())
			cmd := exec.Command(os.Args[0], "-test.run=^TestAcquisitionKilledHelper$")
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_KILL=1", "PODCAIRN_TEST_CONFIG="+config, "PODCAIRN_TEST_MEDIA="+media, "PODCAIRN_TEST_INTENT="+id, "PODCAIRN_TEST_STEP="+step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child not killed: %v %s", e, out)
			}
			for range 2 {
				r, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				phase, hash := acquisitionState(t, r)
				if phase != "archived" || hash != catalogueDigest(data) {
					t.Fatal("incorrect recovery")
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				catMust(t, r.Close())
			}
		})
	}
}

// Cooperative cancellation is not a process crash. A live writer must finish
// recording the checked inode before honoring cancellation; it must not write
// or publish bytes. Existing kill tests still require unrecorded inodes to hold.
func TestAcquisitionCancellationDuringScratchOwnership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(context.Context, *archiveRoots, string, acquisitionFault) (*os.File, error)
		raw    bool
	}{{"raw", createAcquisitionRawWithFault, true}, {"stage", createAcquisitionStageWithFault, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f, e := tc.create(ctx, r, id, func(step string) error {
				if step == "after-"+tc.name+"-create" {
					cancel()
				}
				return nil
			})
			if f != nil || !errors.Is(e, context.Canceled) {
				t.Fatalf("cancelled creation returned %v %v", f, e)
			}
			v, e := loadAcquisitionIntent(t.Context(), r.catalogue, id)
			catMust(t, e)
			name, owner := v.stage, v.stageID
			if tc.raw {
				name, owner = id+".raw", v.rawID
			}
			actual, e := inspectIntentFile(r.staging, name)
			catMust(t, e)
			if !actual.matches(owner) || actual.size != 0 {
				actual.close()
				t.Fatal("cancelled creation lost ownership or wrote bytes")
			}
			actual.close()
			catMust(t, r.Close())
			rest, e := acquireArchiveRoots(t.Context(), config, media, false)
			catMust(t, e)
			defer rest.Close()
			catMust(t, recoverAcquisitions(t.Context(), rest))
			catalogueCount(t, rest.catalogue, "intents", 0)
			catalogueCount(t, rest.catalogue, "staging_holds", 0)
			phase, hash := acquisitionState(t, rest)
			if phase != "pending" || hash != "" {
				t.Fatal(phase, hash)
			}
		})
	}
}
