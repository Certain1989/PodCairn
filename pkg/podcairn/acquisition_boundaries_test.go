package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

var prepublicationBoundaries = []string{
	"before-acquiring-commit", "after-acquiring-commit",
	"before-raw-create", "after-raw-create", "before-raw-record-commit", "after-raw-record-commit",
	"during-raw-stream", "after-raw-stream", "after-raw-file-sync",
	"before-stage-create", "after-stage-create", "before-stage-record-commit", "after-stage-record-commit",
	"before-tag-write", "after-tag-prefix", "before-tag-readback", "after-tag-readback", "after-tag-file-sync", "after-tag-close", "after-raw-close",
	"before-raw-unlink", "after-raw-unlink", "after-raw-dir-sync", "before-raw-clear-commit", "after-raw-clear-commit",
	"before-final-chmod", "after-final-chmod", "after-final-file-sync", "after-prepared-staging-sync", "before-final-close", "after-final-close", "before-prepared-commit", "after-prepared-commit",
}

func nativeIngestFixture(t *testing.T, r *archiveRoots, media string, items int) []byte {
	t.Helper()
	ctx := t.Context()
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, os.WriteFile(filepath.Join(media, "Example", "retained.mp3"), []byte("retained bytes"), os.FileMode(r.permissions.fileMode(false))))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	var observations []RSSItem
	for i := range items {
		item := sampleItem(fmt.Sprintf("sample-%d", i), fmt.Sprintf("Episode %d", i), "Mon, 05 Jan 2026 00:00:00 GMT", fmt.Sprintf("https://example.invalid/media/%d", i))
		item.Enclosure.Length = fmt.Sprint(len(raw))
		observations = append(observations, item)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(observations...)))
	return raw
}
func nativeFixtureClient(raw []byte) HTTPClient {
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": []string{"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
}
func runIngestBoundary(ctx context.Context, r *archiveRoots, raw []byte, fault acquisitionFault) error {
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	if e != nil {
		return e
	}
	id, e := beginAcquisitionWithFault(ctx, r.catalogue, job.id, job.source, job.generation, fault)
	if e != nil {
		return e
	}
	return streamCatalogueEpisodeWithFault(ctx, r, nativeFixtureClient(raw), job, id, fault)
}
func TestPrepublicationKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_PREPUBLICATION") != "1" {
		return
	}
	ctx := t.Context()
	r, e := acquireArchiveRoots(ctx, os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	e = runIngestBoundary(ctx, r, raw, func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatalf("kill point was not reached: %v", e)
}
func TestAcquisitionPrepublicationFault(t *testing.T) {
	testAcquisitionPrepublicationBoundary(t, false, prepublicationBoundaries)
}

// Each boundary has a fresh archive and child process. Split the complete
// kill matrix into independent top-level tests so the race scheduler can
// distribute its measured cost without weakening the recovery assertions.
func TestAcquisitionPrepublicationKillRaw(t *testing.T) {
	testAcquisitionPrepublicationBoundary(t, true, prepublicationBoundaries[:9])
}
func TestAcquisitionPrepublicationKillStage(t *testing.T) {
	testAcquisitionPrepublicationBoundary(t, true, prepublicationBoundaries[9:20])
}
func TestAcquisitionPrepublicationKillFinalize(t *testing.T) {
	testAcquisitionPrepublicationBoundary(t, true, prepublicationBoundaries[20:])
}

func testAcquisitionPrepublicationBoundary(t *testing.T, kill bool, boundaries []string) {
	t.Helper()
	for _, step := range boundaries {
		t.Run(fmt.Sprintf("%s/kill=%t", step, kill), func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			raw := nativeIngestFixture(t, r, media, 1)
			old := filepath.Join(media, "Example", "retained.mp3")
			before, e := os.Stat(old)
			catMust(t, e)
			if kill {
				catMust(t, r.Close())
				cmd := exec.Command(os.Args[0], "-test.run=^TestPrepublicationKillHelper$")
				cmd.Env = append(os.Environ(), "PODCAIRN_TEST_PREPUBLICATION=1", "PODCAIRN_TEST_CONFIG="+config, "PODCAIRN_TEST_MEDIA="+media, "PODCAIRN_TEST_STEP="+step)
				output, e := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(e, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("child not killed: %v %s", e, output)
				}
			} else {
				hit := false
				e = runIngestBoundary(ctx, r, raw, func(s string) error {
					if s == step {
						hit = true
						return errors.New("synthetic boundary stop")
					}
					return nil
				})
				if !hit || e == nil {
					t.Fatal("boundary not interrupted", e)
				}
				catMust(t, r.Close())
			}
			for range 2 {
				rest, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, rest))
				var phase, hash, name string
				catMust(t, rest.catalogue.read(ctx, func(c *sql.Conn) error {
					return c.QueryRowContext(ctx, `SELECT e.phase,coalesce(e.final_sha256,''),coalesce(pc.exact_name,'') FROM episodes e LEFT JOIN path_claims pc ON pc.episode_id=e.episode_id`).Scan(&phase, &hash, &name)
				}))
				want := "pending"
				switch step {
				case "after-prepared-commit":
					want = "archived"
				}
				if phase != want {
					t.Fatalf("phase %q want %q", phase, want)
				}
				entries, e := os.ReadDir(filepath.Join(media, "Example"))
				catMust(t, e)
				if want == "archived" {
					if len(entries) != 2 || name == "" {
						t.Fatal("missing single publication")
					}
					data, e := os.ReadFile(filepath.Join(media, "Example", name))
					catMust(t, e)
					if hash != catalogueDigest(data) || !bytes.Equal(data, raw) {
						t.Fatal("invalid final digest")
					}
				} else if len(entries) != 1 || hash != "" {
					t.Fatal("unprepared publication")
				}
				catalogueCount(t, rest.catalogue, "intents", 0)
				catalogueCount(t, rest.catalogue, "staging_holds", 0)
				left, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
				catMust(t, e)
				if len(left) != 0 {
					t.Fatal("scratch remains", left)
				}
				actual, e := os.ReadFile(old)
				catMust(t, e)
				after, e := os.Stat(old)
				catMust(t, e)
				if string(actual) != "retained bytes" || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
					t.Fatal("older media changed")
				}
				catMust(t, rest.Close())
			}
		})
	}
}
func TestAcquisitionLinkCollisionAtSyscall(t *testing.T) {
	// The child changes only its own process umask; the rest of the test
	// suite, including any background workers, keeps its original mask.
	if os.Getenv("PODCAIRN_TEST_LINK_COLLISION_UMASK") == "077" {
		syscall.Umask(077)
		testAcquisitionLinkCollisionAtSyscall(t)
		return
	}
	t.Run("ambient", testAcquisitionLinkCollisionAtSyscall)
	t.Run("restrictive", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAcquisitionLinkCollisionAtSyscall$")
		cmd.Env = append(os.Environ(), "PODCAIRN_TEST_LINK_COLLISION_UMASK=077")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restrictive umask: %v %s", err, output)
		}
	})
}

func testAcquisitionLinkCollisionAtSyscall(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	foreign := filepath.Join(media, "Example", testFinalName)
	e := finishAcquisition(ctx, r, id, func(step string) error {
		if step == "before-link" {
			return os.WriteFile(foreign, []byte("foreign bytes"), 0640)
		}
		return nil
	})
	if !errors.Is(e, errAcquisitionHeld) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	for range 2 {
		rest, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		phase, hash := acquisitionState(t, rest)
		if phase != "held" || hash != "" {
			t.Fatal("collision adopted")
		}
		data, e := os.ReadFile(foreign)
		catMust(t, e)
		if string(data) != "foreign bytes" {
			t.Fatal("collision overwritten")
		}
		catMust(t, rest.Close())
	}
}

// Only the empty file of an unfinished creation is known by its name alone.
func TestUnidentifiedScratch(t *testing.T) {
	dir := privateTestDir(t, filepath.Join(t.TempDir(), "staging"))
	d, e := openAbsoluteDir(dir)
	catMust(t, e)
	defer d.Close()
	for _, tc := range []struct {
		name  string
		setup func(path string) error
		id    func(*intentFile) intentIdentity
		want  bool
	}{
		{"empty", func(p string) error { return os.WriteFile(p, nil, 0600) }, nil, true},
		{"with content", func(p string) error { return os.WriteFile(p, []byte("x"), 0600) }, nil, false},
		{"other permissions", func(p string) error { return errors.Join(os.WriteFile(p, nil, 0600), os.Chmod(p, 0640)) }, nil, false},
		{"second name", func(p string) error { return errors.Join(os.WriteFile(p, nil, 0600), os.Link(p, p+".other")) }, nil, false},
		{"another file recorded", func(p string) error { return os.WriteFile(p, nil, 0600) }, func(f *intentFile) intentIdentity { v := f.id; v.inode += "1"; return v }, false},
		{"recorded with content", func(p string) error { return os.WriteFile(p, []byte("x"), 0600) }, func(f *intentFile) intentIdentity { return f.id }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := foldName(tc.name)
			catMust(t, tc.setup(filepath.Join(dir, name)))
			f, e := inspectIntentFile(d, name)
			catMust(t, e)
			defer f.close()
			var id intentIdentity
			if tc.id != nil {
				id = tc.id(f)
			}
			if f.scratch(id) != tc.want {
				t.Fatal("not", tc.want)
			}
		})
	}
	if (*intentFile)(nil).scratch(intentIdentity{}) {
		t.Fatal("missing file")
	}
}
