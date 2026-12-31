package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Take the real catalogue mutex at a synthetic lifecycle boundary. The
// production TryLock path, not a fabricated SQL/commit error, supplies busy.
func TestRepairRawRemovalContention(t *testing.T) {
	ctx := t.Context()
	r, cfg, episode, path, raw, final, item := upstreamRepairFixture(t)
	check := func() {
		t.Helper()
		if r.catalogue.recoveryRequired() {
			t.Fatal("ordinary failure poisoned catalogue")
		}
		catalogueCount(t, r.catalogue, "intents", 0)
		catalogueCount(t, r.catalogue, "repair_history", 0)
		entries, e := os.ReadDir(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging))
		catMust(t, e)
		if len(entries) != 0 {
			t.Fatal("scratch remains")
		}
		repairAbsent(t, path)
	}
	preview := func(ctx context.Context, client HTTPClient, fault acquisitionFault) (repairReport, error) {
		return previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, fault)
	}
	client := repairFixtureClient(t, item.Enclosure.URL, raw)
	// A lock held beyond a request's wait for the catalogue doesn't lose what
	// was done: recording the removal waits longer than a request.
	// Ensure that the mutex is eventually released even on a test failure.
	occupy := func(duration time.Duration) {
		c := r.catalogue
		c.mu.Lock()
		// A foreground read waits briefly for the catalogue; bound this probe.
		probe, stop := context.WithTimeout(ctx, 10*time.Millisecond)
		e := c.read(probe, func(*sql.Conn) error { return errors.New("unexpected catalogue access") })
		stop()
		if !errors.Is(e, errWriterBusy) {
			c.mu.Unlock()
			t.Fatalf("expected actual busy, got %v", e)
		}
		time.AfterFunc(duration, c.mu.Unlock)
	}
	first, e := preview(ctx, client, func(step string) error {
		if step == "after-raw-unlink" {
			occupy(catalogueRequestWait + time.Second)
		}
		return nil
	})
	catMust(t, e)
	if first.Status != "awaiting-confirmation" {
		t.Fatal("removal not recorded", first.Status)
	}
	done, e := loadRepair(ctx, r.catalogue, first.Transaction)
	catMust(t, e)
	catMust(t, cancelRepairPreview(ctx, r, done))
	check()
	// Cancellation at the same boundary while the catalogue is briefly busy
	// must not cancel the separately bounded private cleanup.
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	if _, e := preview(cancelled, client, func(step string) error {
		if step == "after-raw-unlink" {
			occupy(100 * time.Millisecond)
			stop()
		}
		return nil
	}); !errors.Is(e, context.Canceled) {
		t.Fatalf("post-unlink cancel: %v", e)
	}
	check()
	// The initial ordinary partial-cleanup read also sees real contention.
	truncated := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: &repairCloseHook{Reader: bytes.NewReader(raw[:len(raw)/2]), hook: func() { occupy(catalogueRequestWait + time.Second) }}}, nil
	})
	if _, e := preview(ctx, truncated, nil); !errors.Is(e, errBodyRead) {
		t.Fatalf("truncated transfer: %v", e)
	}
	check()
	// The pause for the publisher was recorded although the catalogue was busy.
	if _, e := preview(ctx, client, nil); !errors.Is(e, errUpstreamDeferred) {
		t.Fatalf("pause not recorded: %v", e)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM upstream_retry`); return e }))
	// A brief post-unlink conflict can instead finish the original preview.
	p, e := preview(ctx, client, func(step string) error {
		if step == "after-raw-unlink" {
			occupy(100 * time.Millisecond)
		}
		return nil
	})
	catMust(t, e)
	if p.Status != "awaiting-confirmation" || p.Candidate != catalogueDigest(final) {
		t.Fatal("wrong candidate")
	}
	v, e := loadRepair(ctx, r.catalogue, p.Transaction)
	catMust(t, e)
	if v.rawRemoval || v.rawID.inode != "" {
		t.Fatal("ready preview retains raw proof")
	}
	repairAbsent(t, path)
	catalogueCount(t, r.catalogue, "repair_history", 0)
	catMust(t, cancelRepairPreview(ctx, r, v))
	check()
	catMust(t, r.Close())
	for range 2 {
		r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, r))
		check()
		catMust(t, r.Close())
	}
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	p, e = preview(ctx, client, nil)
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, final)
	catalogueCount(t, r.catalogue, "repair_history", 1)
}

type repairCloseHook struct {
	io.Reader
	hook   func()
	closed bool
}

func (b *repairCloseHook) Close() error {
	if !b.closed {
		b.closed = true
		b.hook()
	}
	return nil
}

func TestRepairRawRemovalUncertainEvidence(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"changed-raw", "foreign-raw", "raw-alias", "changed-stage", "foreign-after-unlink", "copied", "poisoned"} {
		t.Run(scenario, func(t *testing.T) {
			r, cfg, episode, path, raw, final, item := upstreamRepairFixture(t)
			injected := errors.New("synthetic interruption")
			step := "after-repair-raw-removal-decision"
			if scenario == "foreign-after-unlink" || scenario == "copied" || scenario == "poisoned" {
				step = "after-raw-unlink"
			}
			var called bool
			_, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, func(s string) error {
				if s == step {
					called = true
					if scenario == "poisoned" {
						r.catalogue.requireRecovery()
						return nil
					}
					return injected
				}
				return nil
			})
			if !called {
				t.Fatal("fault not reached")
			}
			if scenario == "poisoned" {
				if !errors.Is(e, errCatalogueUncertain) || !r.catalogue.recoveryRequired() {
					t.Fatalf("poisoned continuation: %v", e)
				}
			} else if !errors.Is(e, injected) {
				t.Fatal(e)
			}
			repairAbsent(t, path)
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			var id string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT txn_id FROM intents WHERE kind='repair'`).Scan(&id)
			}))
			v, e := loadRepair(ctx, r.catalogue, id)
			catMust(t, e)
			if !v.rawRemoval || v.hash != "" || v.token != "" || v.approved != "" {
				t.Fatal("invalid removal decision")
			}
			catMust(t, r.Close())
			stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, id+".mp3")
			scratch := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, id+".raw")
			wantStage, wantRaw := final, raw
			held := true
			switch scenario {
			case "changed-raw":
				wantRaw = append([]byte(nil), raw...)
				wantRaw[0] ^= 1
				catMust(t, os.WriteFile(scratch, wantRaw, 0600))
			case "foreign-raw":
				catMust(t, os.Rename(scratch, scratch+".foreign"))
				catMust(t, os.WriteFile(scratch, raw, 0600))
			case "raw-alias":
				catMust(t, os.Link(scratch, scratch+".alias"))
			case "changed-stage":
				wantStage = append([]byte(nil), final...)
				wantStage[0] ^= 1
				catMust(t, os.WriteFile(stage, wantStage, 0640))
			case "foreign-after-unlink":
				catMust(t, os.WriteFile(scratch, raw, 0600))
			case "copied":
				backup := privateTestDir(t, filepath.Join(t.TempDir(), "raw-removal-snapshot"))
				catMust(t, backupArchive(ctx, cfg, backup, false))
				for _, logical := range []bool{false, true} {
					target := emptyRestoreTargets(t, cfg)
					catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
					clone, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
					catMust(t, e)
					catMust(t, recoverAcquisitions(ctx, clone))
					copied, e := loadRepair(ctx, clone.catalogue, id)
					catMust(t, e)
					if copied.hold != "restored-identity-unverified" {
						t.Fatal("copied proof authorized cleanup")
					}
					repairBytes(t, filepath.Join(target.MediaDir, archivePrivate, archiveStaging, id+".mp3"), final)
					repairAbsent(t, filepath.Join(target.MediaDir, archivePrivate, archiveStaging, id+".raw"))
					catalogueCount(t, clone.catalogue, "repair_history", 0)
					catMust(t, clone.Close())
				}
				held = false
			case "poisoned":
				held = false
			}
			for range 2 {
				r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				repairAbsent(t, path)
				catalogueCount(t, r.catalogue, "repair_history", 0)
				if held {
					v, e = loadRepair(ctx, r.catalogue, id)
					catMust(t, e)
					if v.hold == "" {
						t.Fatal("uncertain proof not held")
					}
					repairBytes(t, stage, wantStage)
					repairBytes(t, scratch, wantRaw)
				} else {
					catalogueCount(t, r.catalogue, "intents", 0)
					repairAbsent(t, stage)
					repairAbsent(t, scratch)
				}
				catMust(t, r.Close())
			}
		})
	}
}

var _ io.ReadCloser = (*repairCloseHook)(nil)
