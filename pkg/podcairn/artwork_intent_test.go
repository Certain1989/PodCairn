package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func syntheticArtwork(t *testing.T) ([]byte, []byte) {
	t.Helper()
	var raw bytes.Buffer
	catMust(t, png.Encode(&raw, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	data, e := safeCover(raw.Bytes())
	catMust(t, e)
	return raw.Bytes(), data
}
func artworkFixtureClient(t *testing.T) HTTPClient {
	raw, _ := syntheticArtwork(t)
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
		}
		if req.URL.Path == "/art.png" {
			return syntheticResponse(req, raw, "image/png"), nil
		}
		return nil, errors.New("unexpected synthetic request")
	})
}
func runArtworkBoundary(t *testing.T, r *archiveRoots, id string, fault acquisitionFault) error {
	ctx := context.Background()
	_, data := syntheticArtwork(t)
	var scope feedControl
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { var e error; scope, e = loadFeedControl(ctx, q, id); return e }))
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	dir, e := openChildDir(r.media, folder)
	catMust(t, e)
	defer dir.Close()
	_, e = acquireArtworkV4(ctx, r, id, folder, dir, scope, data, fault)
	return e
}
func TestArtworkKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_ARTWORK") != "1" {
		return
	}
	r, e := acquireArchiveRoots(context.Background(), os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	defer r.Close()
	e = runArtworkBoundary(t, r, os.Getenv("PODCAIRN_TEST_ID"), func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatal("kill point not reached", e)
}
func TestArtworkIntentRecovery(t *testing.T) {
	for _, step := range []string{"artwork-intent", "artwork-created", "artwork-identified", "artwork-staged", "artwork-prepared", "artwork-linked", "artwork-final-synced", "artwork-committed", "artwork-unlinked", "artwork-cleanup-synced"} {
		for _, kill := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/kill=%t", step, kill), func(t *testing.T) {
				ctx := context.Background()
				r, config, media := syntheticArchive(t)
				client := artworkFixtureClient(t)
				id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
				catMust(t, e)
				folder, e := catalogueFolder(ctx, r.catalogue, id)
				catMust(t, e)
				_, expected := syntheticArtwork(t)
				path := filepath.Join(media, folder, coverFilename)
				unrelated := filepath.Join(media, folder, "unrelated.txt")
				catMust(t, os.WriteFile(unrelated, []byte("preserve"), 0640))
				if kill {
					catMust(t, r.Close())
					cmd := exec.Command(os.Args[0], "-test.run=^TestArtworkKillHelper$")
					cmd.Env = append(os.Environ(), "PODCAIRN_TEST_ARTWORK=1", "PODCAIRN_TEST_CONFIG="+config, "PODCAIRN_TEST_MEDIA="+media, "PODCAIRN_TEST_ID="+id, "PODCAIRN_TEST_STEP="+step)
					out, e := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(e, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
						t.Fatalf("child was not killed: %v %s", e, out)
					}
				} else {
					interrupted := errors.New("synthetic interruption")
					e = runArtworkBoundary(t, r, id, func(s string) error {
						if s == step {
							return interrupted
						}
						return nil
					})
					if !errors.Is(e, interrupted) {
						t.Fatal("boundary not reached", e)
					}
					catMust(t, r.Close())
				}
				for attempt := range 2 {
					r, e = acquireArchiveRoots(ctx, config, media, false)
					catMust(t, e)
					catMust(t, recoverAcquisitions(ctx, r))
					repairBytes(t, unrelated, []byte("preserve"))
					switch step {
					case "artwork-intent", "artwork-identified":
						if _, e = os.Stat(path); !os.IsNotExist(e) && attempt == 0 {
							t.Fatal("unprepared publication", e)
						}
					case "artwork-created":
						if attempt == 0 {
							v, e := loadArtworkIntent(ctx, r.catalogue, id)
							catMust(t, e)
							if v.stageID.inode != "" {
								t.Fatal("invented physical identity")
							}
							p := filepath.Join(media, archivePrivate, archiveStaging, v.name)
							before, e := os.Stat(p)
							catMust(t, e)
							if _, e = os.Stat(path); !os.IsNotExist(e) {
								t.Fatal("unknown stage published")
							}
							if _, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media)); e == nil {
								t.Fatal("unknown stage adopted")
							}
							after, e := os.Stat(p)
							catMust(t, e)
							if !os.SameFile(before, after) {
								t.Fatal("unknown stage changed")
							}
							catMust(t, os.Remove(p))
							s := newScheduler(ctx, &App{Roots: r, Client: client, Heartbeat: NewPollHeartbeat()})
							s.pollArchive()
						}
					default:
						repairBytes(t, path, expected)
					}
					_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
					catMust(t, e)
					repairBytes(t, path, expected)
					catalogueCount(t, r.catalogue, "artwork_intents", 0)
					catalogueCount(t, r.catalogue, "artwork_evidence", 1)
					catalogueCount(t, r.catalogue, "staging_holds", 0)
					es, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
					catMust(t, e)
					if len(es) != 0 {
						t.Fatal("stage alias not removed")
					}
					catMust(t, r.Close())
				}
			})
		}
	}
}

func TestArtworkPreparedCollisionAndPausedRecovery(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	client := artworkFixtureClient(t)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	stop := errors.New("stop after link")
	e = runArtworkBoundary(t, r, id, func(step string) error {
		if step == "artwork-linked" {
			return stop
		}
		return nil
	})
	if !errors.Is(e, stop) {
		t.Fatal(e)
	}
	_, e = catalogueCover(ctx, r, id)
	if e == nil {
		t.Fatal("uncommitted cover exposed")
	}
	alias := filepath.Join(media, folder, "COVER.JPG")
	catMust(t, os.WriteFile(alias, []byte("foreign"), 0640))
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	var calls int
	s := newScheduler(ctx, &App{Roots: r, Client: fixtureHTTP(func(req *http.Request) (*http.Response, error) { calls++; return nil, errors.New("paused upstream") }), Heartbeat: NewPollHeartbeat()})
	s.pollArchive()
	repairBytes(t, alias, []byte("foreign"))
	catalogueCount(t, r.catalogue, "artwork_intents", 1)
	catMust(t, os.Remove(alias))
	s.pollArchive()
	catalogueCount(t, r.catalogue, "artwork_intents", 0)
	catalogueCount(t, r.catalogue, "artwork_evidence", 1)
	_, data := syntheticArtwork(t)
	repairBytes(t, filepath.Join(media, folder, coverFilename), data)
	if calls != 0 {
		t.Fatal("retired subscription fetched")
	}
}
