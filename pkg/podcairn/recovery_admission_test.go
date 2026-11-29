package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUnresolvedAcquisitionRequiresRestart(t *testing.T) {
	for _, boundary := range []string{"transport", "before-archive-commit", "before-cleanup-commit"} {
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchive(t)
			raw := nativeIngestFixture(t, r, media, 1)
			old := filepath.Join(media, "Example", "retained.mp3")
			prior, e := os.Stat(old)
			catMust(t, e)
			otherFeed := `<rss version="2.0"><channel><title>Other</title><item><guid>another</guid><title>Other episode</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://other.invalid/media" length="100" type="audio/mpeg"/></item></channel></rss>`
			other, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(otherFeed))}, nil
			}), "https://other.invalid/feed")
			catMust(t, e)
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			locked := false
			lock := func() { r.catalogue.mu.Lock(); locked = true }
			client := nativeFixtureClient(raw)
			if boundary == "transport" {
				client = fixtureHTTP(func(*http.Request) (*http.Response, error) {
					lock()
					return nil, errors.New("synthetic transport failure")
				})
			}
			e = ingestCatalogueEpisodeWithFault(ctx, r, client, job, func(step string) error {
				if step == boundary {
					lock()
				}
				return nil
			})
			if locked {
				r.catalogue.mu.Unlock()
			}
			if !locked || !errors.Is(e, errCatalogueUncertain) {
				t.Fatalf("unresolved intent did not stop writer: %v", e)
			}
			select {
			case <-r.catalogue.poisoned:
			default:
				t.Fatal("supervisor not notified")
			}
			if e = r.catalogue.read(ctx, func(*sql.Conn) error { t.Fatal("read allowed after recovery request"); return nil }); !errors.Is(e, errCatalogueUncertain) {
				t.Fatal(e)
			}
			if e = r.catalogue.write(ctx, func(*sql.Tx) error { t.Fatal("write allowed after recovery request"); return nil }); !errors.Is(e, errCatalogueUncertain) {
				t.Fatal(e)
			}
			w := httptest.NewRecorder()
			(&App{Roots: r}).handleHealthz(w, httptest.NewRequest("GET", "/healthz", nil))
			if w.Code != 503 || !strings.Contains(w.Body.String(), "recovery required") {
				t.Fatal("readiness failed to signal")
			}
			catMust(t, r.Close())
			for restart := range 2 {
				rest, e := acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, rest))
				catalogueCount(t, rest.catalogue, "intents", 0)
				var phase, digest, name string
				catMust(t, rest.catalogue.read(ctx, func(c *sql.Conn) error {
					return c.QueryRowContext(ctx, `SELECT e.phase,coalesce(e.final_sha256,''),coalesce(p.exact_name,'') FROM episodes e LEFT JOIN path_claims p ON p.episode_id=e.episode_id WHERE e.episode_id=?`, job.id).Scan(&phase, &digest, &name)
				}))
				if boundary == "transport" {
					if phase != "pending" || digest != "" {
						t.Fatal("failed stream falsely archived")
					}
				} else {
					if phase != "archived" || name == "" {
						t.Fatal("prepared publication did not reconcile")
					}
					final, e := os.ReadFile(filepath.Join(media, "Example", name))
					catMust(t, e)
					if catalogueDigest(final) != digest {
						t.Fatal("final digest mismatch")
					}
				}
				got, e := os.ReadFile(old)
				catMust(t, e)
				after, e := os.Stat(old)
				catMust(t, e)
				if string(got) != "retained bytes" || !os.SameFile(prior, after) || !prior.ModTime().Equal(after.ModTime()) {
					t.Fatal("unrelated bytes changed")
				}
				item := sampleItem("sample-0", "Episode 0", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/media/0")
				item.Enclosure.Length = fmt.Sprint(len(raw))
				catMust(t, mergeCatalogueFeed(ctx, rest.catalogue, testPodcastID, testCatalogueFeedScope(int64(1+restart)), feedWith(item, sampleItem("next", "Next", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/next"))))
				_, e = nextCatalogueJob(ctx, rest.catalogue, other)
				catMust(t, e)
				catMust(t, rest.Close())
			}
		})
	}
}

func TestResolvedAcquisitionFailureDoesNotStopWriter(t *testing.T) {
	ctx := context.Background()
	for _, unqualified := range []bool{false, true} {
		t.Run(fmt.Sprintf("unqualified=%t", unqualified), func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if !unqualified {
					return nil, errors.New("synthetic transport failure")
				}
				return &http.Response{StatusCode: 200, Request: req, Header: http.Header{"Content-Type": []string{"text/html"}}, Body: io.NopCloser(strings.NewReader("synthetic"))}, nil
			})
			if e = ingestCatalogueEpisode(ctx, r, client, job); e == nil || errors.Is(e, errCatalogueUncertain) {
				t.Fatalf("unexpected acquisition outcome: %v", e)
			}
			if r.catalogue.recoveryRequired() {
				t.Fatal("resolved error stopped writer")
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			var phase string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT phase FROM episodes WHERE episode_id=?`, job.id).Scan(&phase)
			}))
			if unqualified && phase != "held" || !unqualified && phase != "pending" {
				t.Fatal(phase)
			}
		})
	}
}

func TestRestoreAdmissionIncludesFinalJournal(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	// Valid schema with retained free pages makes the native DB appreciably
	// larger than its logical export, without allocating real archive media.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`CREATE TABLE test_allocation(data BLOB); INSERT INTO test_allocation VALUES(zeroblob(100663296)); DROP TABLE test_allocation;`)
		return e
	}))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	bd, e := openAbsoluteDir(backup)
	catMust(t, e)
	defer bd.Close()
	m, e := readBackup(ctx, bd)
	catMust(t, e)
	_, logicalBytes, e := preflightBackupConfig(ctx, bd, cfg, m)
	catMust(t, e)
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			a, b, rebuild, e := restoreSpaceBudget(m, logicalBytes, logical)
			catMust(t, e)
			copyInventory := m.Trees["config"]
			if logical {
				copyInventory.Entries = slices.DeleteFunc(slices.Clone(copyInventory.Entries), func(v inventoryEntry) bool { return v.Path == catalogueName })
			}
			copyConfig, e := inventoryReservation(copyInventory)
			catMust(t, e)
			if logical {
				copyConfig += rebuild
			}
			// Leave space for copies (and for logical database construction), but
			// not the subsequent full journal. No physical filling of the device.
			target := emptyRestoreTargets(t, cfg)
			d, e := openAbsoluteDir(target.ConfigDir)
			catMust(t, e)
			defer d.Close()
			avail, total, e := availableDisk(d)
			catMust(t, e)
			usable := avail - max(maxEpisodeBytes, total/20)
			if usable <= a+b+(8<<20) {
				t.Skip("insufficient fixture capacity for simulated pressure")
			}
			release, e := reserveSharedDisk(d, usable-copyConfig-b-(2<<20))
			catMust(t, e)
			defer release()
			if e = restoreArchiveMode(ctx, target, backup, false, logical); !errors.Is(e, errBudget) {
				t.Fatalf("expected refusal before writes: %v", e)
			}
			assertEmptyRestoreTargets(t, target)
			release()
			avail, total, e = availableDisk(d)
			catMust(t, e)
			usable = avail - max(maxEpisodeBytes, total/20)
			releaseEnough, e := reserveSharedDisk(d, usable-a-b-(8<<20))
			catMust(t, e)
			defer releaseEnough()
			catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
			releaseEnough()
			restored, _, e := openConfiguredArchive(ctx, target, false)
			catMust(t, e)
			catalogueCount(t, restored.catalogue, "episodes", 1)
			catMust(t, restored.Close())
			// Simulated independent device capacities: media's reserved bytes do
			// not count against config; a config journal shortage is still refused.
			var ledger diskLedger
			const floor = int64(2 << 30)
			capacity := func(n int64) diskSpace { return func() (int64, int64, error) { return floor + n, floor + n, nil } }
			rm, e := ledger.reserveDevice(2, capacity(b), b)
			catMust(t, e)
			defer rm()
			if rc, e := ledger.reserveDevice(1, capacity(a-1), a); !errors.Is(e, errBudget) {
				if rc != nil {
					rc()
				}
				t.Fatalf("short config device accepted: %v", e)
			}
			rc, e := ledger.reserveDevice(1, capacity(a), a)
			catMust(t, e)
			rc()
		})
	}
}
