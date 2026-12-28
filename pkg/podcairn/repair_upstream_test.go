package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Acquire a real qualified MP3 through the existing pipeline and then remove
// it. The only network observations are synthetic, scoped fixture responses.
func upstreamRepairFixture(t *testing.T) (*archiveRoots, Config, string, string, []byte, []byte, RSSItem) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-repair", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio?token=synthetic-private-value")
	item.Enclosure.Length = fmt.Sprint(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, repairFixtureClient(t, item.Enclosure.URL, raw), job))
	var name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, job.id).Scan(&name)
	}))
	path := filepath.Join(media, "Example", name)
	final, e := os.ReadFile(path)
	catMust(t, e)
	catMust(t, os.Remove(path))
	return r, cfg, job.id, path, raw, final, item
}
func repairFixtureClient(t *testing.T, locator string, raw []byte) HTTPClient {
	t.Helper()
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != locator {
			t.Fatalf("unscoped candidate request")
		}
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
}
func TestUpstreamExactRepair(t *testing.T) {
	ctx := t.Context()
	r, _, episode, path, raw, final, item := upstreamRepairFixture(t)
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &before))
	plan, e := planRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", qualifiedRepairExchange)
	catMust(t, e)
	if plan.Status != "upstream-candidate-eligible" || plan.Candidate != "" {
		t.Fatal(plan.Status)
	}
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("plan wrote catalogue")
	}
	p, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, nil)
	catMust(t, e)
	if p.Mode != "missing-exact" || p.Candidate != catalogueDigest(final) {
		t.Fatalf("exact candidate misclassified: %+v", p)
	}
	repairAbsent(t, path)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, final)
	catalogueCount(t, r.catalogue, "intents", 0)
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		var mode, source, origin, previous, candidate string
		e := c.QueryRowContext(ctx, `SELECT h.mode,h.source_kind,e.hash_origin,h.previous_sha256,h.candidate_sha256 FROM repair_history h JOIN episodes e ON e.episode_id=h.episode_id`).Scan(&mode, &source, &origin, &previous, &candidate)
		if e != nil {
			return e
		}
		if mode != "exact" || source != "upstream" || origin != "acquired_final" || previous != catalogueDigest(raw) || candidate != previous {
			t.Fatal("bad exact provenance")
		}
		return nil
	}))
}
func TestUpstreamReplacementRecovery(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		for _, step := range []string{"", "after-repair-approval", "after-repair-history", "after-repair-stage-unlink"} {
			t.Run(fmt.Sprintf("damaged=%t/%s", damaged, step), func(t *testing.T) {
				ctx := t.Context()
				r, cfg, episode, path, raw, original, item := upstreamRepairFixture(t)
				mode := "missing-exact"
				qualify := exchangeQualification(qualifiedRepairExchange)
				if damaged {
					mode = "damaged-exact"
					qualify = syntheticExchange
					catMust(t, os.WriteFile(path, []byte("damaged original"), 0640))
					catMust(t, os.Chmod(path, 0640))
				}
				changed := append([]byte(nil), raw...)
				changed[len(changed)-1] ^= 1
				p, e := previewRepair(ctx, r, testPodcastID, episode, "", mode, "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, changed), qualify, nil)
				catMust(t, e)
				if !repairReplacement(p.Mode) || p.Candidate == catalogueDigest(original) {
					t.Fatal("replacement not identified")
				}
				if e = confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, mode, qualify, nil); e == nil {
					t.Fatal("exact approval accepted nonmatching candidate")
				}
				if damaged {
					repairBytes(t, path, []byte("damaged original"))
				} else {
					repairAbsent(t, path)
				}
				candidate, e := os.ReadFile(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, p.Transaction+".mp3"))
				catMust(t, e)
				fault := errors.New("synthetic repair interruption")
				e = confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualify, func(s string) error {
					if s == step {
						return fault
					}
					return nil
				})
				if step == "" {
					catMust(t, e)
				} else {
					if !errors.Is(e, fault) {
						t.Fatal(e)
					}
				}
				catMust(t, r.Close())
				for range 2 {
					reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
					catMust(t, e)
					if damaged {
						v, e := loadRepair(ctx, reopened.catalogue, p.Transaction)
						if e == nil {
							catMust(t, recoverRepairWithQualification(ctx, reopened, v.id, qualify))
						} else if !errors.Is(e, sql.ErrNoRows) {
							t.Fatal(e)
						}
					} else {
						catMust(t, recoverAcquisitions(ctx, reopened))
					}
					repairBytes(t, path, candidate)
					catalogueCount(t, reopened.catalogue, "intents", 0)
					catalogueCount(t, reopened.catalogue, "repair_history", 1)
					catMust(t, reopened.catalogue.read(ctx, func(c *sql.Conn) error {
						var origin, hash, mode, source, previous, candidate string
						e := c.QueryRowContext(ctx, `SELECT e.hash_origin,e.final_sha256,h.mode,h.source_kind,h.previous_sha256,h.candidate_sha256 FROM episodes e JOIN repair_history h ON h.episode_id=e.episode_id WHERE e.episode_id=?`, episode).Scan(&origin, &hash, &mode, &source, &previous, &candidate)
						if e != nil {
							return e
						}
						if origin != "approved_replacement" || hash != p.Candidate || hash != catalogueDigest(changed) || mode != "replacement" || source != "upstream" || previous != catalogueDigest(original) || previous != catalogueDigest(raw) || candidate != hash {
							t.Fatal("replacement provenance lost")
						}
						return nil
					}))
					catMust(t, reopened.Close())
				}
			})
		}
	}
}
func TestUpstreamRepairRejectsStaleAndUnavailable(t *testing.T) {
	for _, scenario := range []string{"absent", "conflict", "404", "changed-generation", "foreign-raw"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, episode, path, raw, _, item := upstreamRepairFixture(t)
			switch scenario {
			case "absent":
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith()))
			case "conflict":
				other := item
				other.Enclosure.URL = "https://example.invalid/unrelated"
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item, other)))
			}
			if scenario == "absent" || scenario == "conflict" {
				if _, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), fixtureHTTP(func(*http.Request) (*http.Response, error) { t.Fatal("unsafe upstream fetch"); return nil, nil }), qualifiedRepairExchange, nil); e == nil {
					t.Fatal("unavailable identity accepted")
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				return
			}
			if scenario == "404" {
				if _, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), fixtureHTTP(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 404, Body: io.NopCloser(bytes.NewReader(nil))}, nil
				}), qualifiedRepairExchange, nil); e == nil {
					t.Fatal("HTTP failure accepted")
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				if r.catalogue.recoveryRequired() {
					t.Fatal("empty failed preview unnecessarily poisoned writer")
				}
				return
			}
			p, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, nil)
			catMust(t, e)
			if scenario == "changed-generation" {
				other := item
				other.Title = "Corrected title"
				// Production refresh cannot invalidate an in-flight repair. Inject a
				// stale-generation state directly to test the independent approval gate.
				if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(other)); e == nil {
					t.Fatal("refresh changed active repair generation")
				}
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.Exec(`UPDATE podcasts SET generation=generation+1 WHERE podcast_id=?`, testPodcastID)
					return e
				}))
			} else {
				catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, p.Transaction+".raw"), []byte("unknown"), 0600))
			}
			if e = confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil); e == nil {
				t.Fatal("stale or foreign evidence accepted")
			}
			repairAbsent(t, path)
			catalogueCount(t, r.catalogue, "repair_history", 0)
		})
	}
}

func TestUpstreamPreviewInterruption(t *testing.T) {
	for _, step := range []string{"after-preview-intent", "after-raw-create", "after-raw-record-commit", "after-raw-stream", "before-tag-readback", "after-repair-raw-removal-decision", "before-raw-unlink", "after-raw-unlink", "after-raw-dir-sync", "before-raw-clear-commit", "after-raw-clear-commit", "after-preview-ready"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, episode, path, raw, _, item := upstreamRepairFixture(t)
			fault := errors.New("synthetic interruption")
			_, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, func(s string) error {
				if s == step {
					return fault
				}
				return nil
			})
			if !errors.Is(e, fault) {
				t.Fatalf("fault not reached: %v", e)
			}
			repairAbsent(t, path)
			catMust(t, r.Close())
			for range 2 {
				reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, reopened))
				repairAbsent(t, path)
				catalogueCount(t, reopened.catalogue, "repair_history", 0)
				switch step {
				case "after-preview-intent", "after-raw-record-commit", "after-raw-stream", "before-tag-readback", "after-repair-raw-removal-decision", "before-raw-unlink", "after-raw-unlink", "after-raw-dir-sync", "before-raw-clear-commit":
					catalogueCount(t, reopened.catalogue, "intents", 0)
					entries, e := os.ReadDir(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging))
					catMust(t, e)
					if len(entries) != 0 {
						t.Fatal("proven scratch remains")
					}
				default:
					catalogueCount(t, reopened.catalogue, "intents", 1)
				}
				catMust(t, reopened.Close())
			}
		})
	}
}

func TestCopiedReplacementRetainsDamagedOriginal(t *testing.T) {
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			ctx := t.Context()
			r, cfg, episode, path, raw, _, item := upstreamRepairFixture(t)
			old := []byte("synthetic damaged original")
			catMust(t, os.WriteFile(path, old, 0640))
			catMust(t, os.Chmod(path, 0640))
			changed := append([]byte(nil), raw...)
			changed[len(changed)-1] ^= 1
			p, e := previewRepair(ctx, r, testPodcastID, episode, "", "damaged-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, changed), syntheticExchange, nil)
			catMust(t, e)
			if p.Mode != "damaged-replacement" {
				t.Fatal(p.Mode)
			}
			fault := errors.New("synthetic interruption")
			e = confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, syntheticExchange, func(s string) error {
				if s == "after-repair-history" {
					return fault
				}
				return nil
			})
			if !errors.Is(e, fault) {
				t.Fatal(e)
			}
			final, e := os.ReadFile(path)
			catMust(t, e)
			if catalogueDigest(final) != p.Candidate {
				t.Fatal("wrong final")
			}
			stage := filepath.Join(archivePrivate, archiveStaging, p.Transaction+".mp3")
			repairBytes(t, filepath.Join(cfg.MediaDir, stage), old)
			catMust(t, r.Close())
			snapshot := privateTestDir(t, filepath.Join(t.TempDir(), "interrupted"))
			catMust(t, backupArchive(ctx, cfg, snapshot, false))
			target := t.TempDir()
			cfg.ConfigDir = privateTestDir(t, filepath.Join(target, "config"))
			cfg.MediaDir = testRestoreMediaDir(t, filepath.Join(target, "media"), cfg.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, cfg, snapshot, false, logical))
			reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer reopened.Close()
			catMust(t, recoverAcquisitions(ctx, reopened))
			v, e := loadRepair(ctx, reopened.catalogue, p.Transaction)
			catMust(t, e)
			if v.hold != "restored-identity-unverified" {
				t.Fatal(v.hold)
			}
			catalogueCount(t, reopened.catalogue, "repair_history", 1)
			repairBytes(t, filepath.Join(cfg.MediaDir, "Example", filepath.Base(path)), final)
			repairBytes(t, filepath.Join(cfg.MediaDir, stage), old)
		})
	}
}

// Older normalized archives retain exact reconstruction, while explicit
// replacement approval records the unchanged publisher original as baseline.

// A refused repair from the publisher says what to do, and is not shown as an
// interrupted change of the archive.
func TestUpstreamRepairNamesReason(t *testing.T) {
	ctx := t.Context()
	r, _, episode, _, raw, _, item := upstreamRepairFixture(t)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: repairFixtureClient(t, item.Enclosure.URL, raw)}
	job := schedulerJob{kind: "repair-plan", podcastID: testPodcastID, episode: episode, repair: repairJobSpec{authority: browserRepairAuthority("synthetic"), mode: "missing-exact", source: "upstream"}}
	for _, step := range []struct {
		change func() error
		status string
		note   string
	}{
		{func() error { return nil }, "upstream-candidate-eligible", ""},
		{func() error {
			return r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE episodes SET availability='absent'`)
				return e
			})
		}, "upstream-unavailable", "no audio that clearly belongs"},
		{func() error { _, e := setCataloguePause(ctx, r, testPodcastID, true, nil); return e }, "upstream-unavailable", "This podcast is paused"},
		{func() error { _, e := setCataloguePause(ctx, r, testPodcastID, false, nil); return e }, "upstream-unavailable", "Look for new episodes"},
	} {
		catMust(t, step.change())
		report, e := executeRepairJob(ctx, app, job)
		if e != nil || report.Status != step.status || !strings.Contains(report.Note, step.note) || step.note != "" && !strings.HasSuffix(report.Note, "Nothing was changed.") {
			t.Fatal(report.Status, report.Note, e)
		}
	}
}

// The client of the service sets aside room for the largest episode before a
// request, which the budget of a repair has to hold.
func TestUpstreamRepairWithServiceClient(t *testing.T) {
	r, _, episode, path, raw, final, item := upstreamRepairFixture(t)
	fixture := repairFixtureClient(t, item.Enclosure.URL, raw)
	client := newPolicyCheckedClient(t.Context(), nil)
	client.http.Transport = acquisitionTransport(func(req *http.Request) (*http.Response, error) {
		return fixture.Do(req)
	})
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client}
	job := schedulerJob{kind: "repair-preview", podcastID: testPodcastID, episode: episode, repair: repairJobSpec{authority: browserRepairAuthority("synthetic"), mode: "missing-exact", source: "upstream"}}
	report, e := executeRepairJob(t.Context(), app, job)
	if e != nil || report.Status != "awaiting-confirmation" {
		t.Fatal(report.Status, report.Note, e)
	}
	job.repair.transaction = report.Transaction
	job.kind = "repair-cancel"
	_, e = executeRepairJob(t.Context(), app, job)
	catMust(t, e)
	// The same from the command line.
	request := localRequest{Action: "repair-preview", Episode: episode, RepairMode: "missing-exact", RepairSource: "upstream"}
	report, e = runLocalRepair(t.Context(), r, client, testPodcastID, request)
	if e != nil || report.Status != "awaiting-confirmation" {
		t.Fatal(report.Status, report.Note, e)
	}
	request.Action, request.Transaction, request.Token, request.Confirm = "repair-confirm", report.Transaction, report.Token, true
	report, e = runLocalRepair(t.Context(), r, client, testPodcastID, request)
	if e != nil || report.Status != "restored" {
		t.Fatal(report.Status, report.Note, e)
	}
	repairBytes(t, path, final)
}
