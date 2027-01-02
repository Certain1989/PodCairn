package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// refusedByDisk lets every read of one file fail with the error of a disk that
// has no healthy copy, while its name, size and times stay as they are.
type refusedByDisk struct {
	context.Context
	path string
	ino  uint64
}

func refuseReads(t *testing.T, path string) refusedByDisk {
	t.Helper()
	real, e := filepath.EvalSymlinks(path)
	catMust(t, e)
	var st unix.Stat_t
	catMust(t, unix.Stat(real, &st))
	return refusedByDisk{t.Context(), real, st.Ino}
}

func (l refusedByDisk) Err() error {
	// Only the loops that read a file ask at a moment that stands for a read.
	callers := make([]uintptr, 6)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	reads := false
	for more := true; more && !reads; {
		var f runtime.Frame
		f, more = frames.Next()
		for _, name := range []string{".observeVerification", ".digestIntentFileBounded", ".diskRefuses"} {
			reads = reads || strings.HasSuffix(f.Function, name)
		}
		if !strings.HasSuffix(f.Function, ".Err") {
			break
		}
	}
	if !reads {
		return l.Context.Err()
	}
	open, _ := os.ReadDir("/proc/self/fd")
	for _, x := range open {
		if name, _ := os.Readlink("/proc/self/fd/" + x.Name()); name != l.path {
			continue
		}
		fd, _ := strconv.Atoi(x.Name())
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Ino != l.ino {
			continue // another file has its name by now
		}
		// Its address 0 is never mapped, so reading there is a read error.
		if bad, e := unix.Open("/proc/self/mem", unix.O_RDONLY|unix.O_CLOEXEC, 0); e == nil {
			_ = unix.Dup3(bad, fd, unix.O_CLOEXEC)
			_ = unix.Close(bad)
		}
	}
	return l.Context.Err()
}

func unreadableRepairFixture(t *testing.T) (*archiveRoots, Config, string, string, []byte, context.Context) {
	t.Helper()
	r, cfg, backup, path, data := missingRepairFixture(t)
	catMust(t, os.WriteFile(path, []byte("what is left of it"), 0640))
	catMust(t, os.Chmod(path, 0640))
	return r, cfg, backup, path, data, refuseReads(t, path)
}

// The unreadable file stays where it is until the approval. It is gone only
// when the archived bytes are back, wherever the repair is interrupted.
func TestUnreadableRepairRestarts(t *testing.T) {
	for _, step := range []string{"", "after-repair-approval", "before-repair-aside", "after-repair-aside", "after-repair-aside-record", "after-aside-recovery-sync", "before-repair-link", "after-repair-link", "before-repair-history", "after-repair-history", "after-repair-stage-unlink", "after-repair-stage-sync", "after-repair-aside-removal"} {
		t.Run(step, func(t *testing.T) {
			r, cfg, backup, path, data, ctx := unreadableRepairFixture(t)
			old, e := os.ReadFile(path)
			catMust(t, e)
			plan, _, e := planExactRepair(ctx, r, testPodcastID, testEpisodeID, backup, "missing-exact", qualifiedRepairExchange)
			catMust(t, e)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			if !plan.Unreadable || !p.Unreadable || p.Observed != "" {
				t.Fatal("the unreadable file is not named", plan, p)
			}
			repairBytes(t, path, old)
			kept := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction))
			fault, hit := errors.New("synthetic interruption"), false
			e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
				if s == step {
					hit = true
					return fault
				}
				return nil
			})
			if step == "" {
				catMust(t, e)
			} else if !hit || !errors.Is(e, fault) {
				t.Fatalf("fault not reached: %v", e)
			}
			switch step {
			case "after-repair-approval", "before-repair-aside":
				repairBytes(t, path, old)
				catMust(t, r.Close())
				r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, finishExactRepair(ctx, r, p.Transaction, qualifiedRepairExchange, nil))
			case "", "after-repair-aside-removal":
				repairAbsent(t, kept)
			default:
				repairBytes(t, kept, old)
			}
			catMust(t, r.Close())
			for range 2 {
				r, e := acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(t.Context(), r))
				repairBytes(t, path, data)
				if step == "after-repair-aside" {
					repairBytes(t, kept, old) // nothing proves that it is unchanged
				} else {
					repairAbsent(t, kept)
				}
				assertExactHistory(t, r, p.Transaction, data)
				catMust(t, r.Close())
			}
		})
	}
}

// Nothing is moved when the file can be read after all, when its permissions
// are the reason, or when the approval is obsolete.
func TestUnreadableRepairRefusals(t *testing.T) {
	r, cfg, backup, path, _, ctx := unreadableRepairFixture(t)
	old, e := os.ReadFile(path)
	catMust(t, e)
	if p, e := previewExactRepair(ctx, r, testPodcastID, testEpisodeID, backup, "damaged-exact", qualifiedRepairExchange, nil); !errors.Is(e, errRepairHeld) || p.Status != "unreadable" || explainReplacement(r.catalogue, &p, e) != nil || !strings.Contains(p.Note, "missing or can’t be read") {
		t.Fatal(p, e)
	}
	catMust(t, os.Chmod(path, 0600))
	if p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil); !errors.Is(e, errRepairHeld) || p.Status != "unreadable" || explainReplacement(r.catalogue, &p, e) != nil || !strings.Contains(p.Note, "permissions") {
		t.Fatal(p, e)
	}
	catMust(t, os.Chmod(path, 0640))
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	if e = confirmMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil); !errors.Is(e, errRepairHeld) {
		t.Fatal("a readable file was set aside", e)
	}
	fault := errors.New("synthetic interruption")
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
		if s == "after-repair-approval" {
			return fault
		}
		return nil
	}); !errors.Is(e, fault) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		return exactlyOne(tx.Exec(`UPDATE podcasts SET generation=generation+1 WHERE podcast_id=?`, testPodcastID))
	}))
	catMust(t, finishExactRepair(ctx, r, p.Transaction, qualifiedRepairExchange, nil))
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "repair_history", 0)
	repairBytes(t, path, old)
	repairAbsent(t, filepath.Join(filepath.Dir(filepath.Dir(path)), archivePrivate, archiveRecovery, unreadableName(p.Transaction)))
}

// A file of this name that is in the way is neither replaced nor removed.
func TestUnreadableRepairKeepsOccupant(t *testing.T) {
	r, cfg, backup, path, _, ctx := unreadableRepairFixture(t)
	old, e := os.ReadFile(path)
	catMust(t, e)
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	kept := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction))
	catMust(t, os.WriteFile(kept, []byte("occupant"), 0600))
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil); !errors.Is(e, errRepairHeld) {
		t.Fatal(e)
	}
	repairBytes(t, kept, []byte("occupant"))
	repairBytes(t, path, old)
}

func TestUnreadableExtraRepair(t *testing.T) {
	for _, step := range []string{"", "companion-repair-approved", "companion-repair-before-aside", "companion-repair-after-aside", "companion-repair-aside-recorded", "after-aside-recovery-sync", "companion-repair-after-publication", "companion-repair-committed"} {
		t.Run(step, func(t *testing.T) {
			cfg, backup, asset, original := companionRepairFixture(t)
			cfg.RepairBackupDir = backup
			path := companionRepairPath(cfg, asset)
			ctx := refuseReads(t, path)
			r, e := acquireConfiguredRoots(t.Context(), cfg, false, false, false)
			catMust(t, e)
			req := localRequest{Archive: publicID(testPodcastID), Companion: asset, Action: "companion-repair-preview", RepairMode: "damaged-exact"}
			run := func(fault acquisitionFault) (companionRepairReport, error) {
				return runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, fault)
			}
			if v, e := run(nil); !errors.Is(e, errRepairHeld) || v.Status != "unreadable" {
				t.Fatal(v, e)
			}
			req.RepairMode = "missing-exact"
			v, e := run(nil)
			catMust(t, e)
			if !v.Unreadable {
				t.Fatal("the unreadable file is not named")
			}
			repairBytes(t, path, original)
			req.Action, req.Transaction, req.Token, req.Confirm = "companion-repair-confirm", v.Transaction, v.Token, true
			kept := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(v.Transaction))
			fault := errors.New("synthetic interruption")
			_, e = run(func(s string) error {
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
				if step == "companion-repair-approved" || step == "companion-repair-before-aside" {
					repairAbsent(t, kept)
				} else {
					repairBytes(t, kept, original)
				}
				catMust(t, reconcileCompanionFileRepair(ctx, r, v.Transaction, qualifiedRepairExchange))
			}
			defer r.Close()
			repairBytes(t, path, original)
			if step == "companion-repair-after-aside" {
				repairBytes(t, kept, original)
			} else {
				repairAbsent(t, kept)
			}
			catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
			catalogueCount(t, r.catalogue, "companion_file_repair_history", 1)
		})
	}
}

// A file that differs can't stand for the unreadable one, so both stay. The
// page says so before the approval, and the result names the kept file.
func TestUnreadableRepairKeepsFileBesideReplacement(t *testing.T) {
	r, cfg, episode, path, raw, original, item := upstreamRepairFixture(t)
	catMust(t, os.WriteFile(path, original, 0640))
	catMust(t, os.Chmod(path, 0640))
	ctx := refuseReads(t, path)
	changed := append([]byte(nil), raw...)
	changed[len(changed)-1] ^= 1
	p, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, changed), qualifiedRepairExchange, nil)
	catMust(t, e)
	if p.Mode != "missing-replacement" || !p.Unreadable {
		t.Fatal(p)
	}
	app := &App{Tmpl: loadTemplates()}
	for _, replacement := range []bool{false, true} {
		w := httptest.NewRecorder()
		app.render(w, httptest.NewRequest("GET", "/", nil), "repair.html", repairPageData{Job: "synthetic", State: "complete", Report: p, CanConfirm: true, Replacement: replacement})
		if body := w.Body.String(); !strings.Contains(body, "The disk can’t read the stored file.") || strings.Contains(body, "It stays there until you delete it.") != replacement {
			t.Fatal(w.Code, body)
		}
	}
	aside := approvedAside(ctx, r.catalogue, p.Transaction)
	// Also when the start after an interruption finishes the repair.
	fault := errors.New("synthetic interruption")
	if e := confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, func(s string) error {
		if s == "after-repair-aside" {
			return fault
		}
		return nil
	}); !errors.Is(e, fault) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	log := captureFaultLog(t)
	catMust(t, recoverAcquisitions(t.Context(), r))
	if !strings.Contains(log.String(), asidePath(p.Transaction)) {
		t.Fatal(log.String())
	}
	repairBytes(t, path, changed)
	repairBytes(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction)), original)
	if note := aside.note(r, p.Transaction); !strings.Contains(note, unreadableName(p.Transaction)) {
		t.Fatal(note)
	}
}

// An approval covers exactly what its preview showed. A file that came later,
// or another one in its place, was never approved and stays where it is.
func TestUnreadableRepairNeedsItsApproval(t *testing.T) {
	replace := func(t *testing.T, path string, content string) {
		t.Helper()
		catMust(t, os.WriteFile(path+".new", []byte(content), 0640))
		catMust(t, os.Chmod(path+".new", 0640))
		catMust(t, os.Rename(path+".new", path))
	}
	refused := func(t *testing.T, ctx context.Context, r *archiveRoots, p repairReport) {
		t.Helper()
		if e := confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil); !errors.Is(e, errRepairHeld) {
			t.Fatal("repaired without approval", e)
		}
		repairAbsent(t, filepath.Join(anchorDir(r.recovery), unreadableName(p.Transaction)))
	}
	t.Run("appeared after the preview", func(t *testing.T) {
		r, _, backup, path, _ := missingRepairFixture(t)
		p, e := previewMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, backup, nil)
		catMust(t, e)
		replace(t, path, "came later")
		refused(t, refuseReads(t, path), r, p)
		repairBytes(t, path, []byte("came later"))
	})
	t.Run("appeared after the approval", func(t *testing.T) {
		// So was every repair that an earlier version left unfinished.
		r, cfg, backup, path, _ := missingRepairFixture(t)
		p, e := previewMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, backup, nil)
		catMust(t, e)
		fault := errors.New("synthetic interruption")
		if e = confirmMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
			if s == "after-repair-approval" {
				return fault
			}
			return nil
		}); !errors.Is(e, fault) {
			t.Fatal(e)
		}
		catMust(t, r.Close())
		r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
		catMust(t, e)
		defer r.Close()
		replace(t, path, "came later")
		if e = finishExactRepair(refuseReads(t, path), r, p.Transaction, qualifiedRepairExchange, nil); !errors.Is(e, errRepairHeld) {
			t.Fatal(e)
		}
		repairBytes(t, path, []byte("came later"))
	})
	t.Run("another file", func(t *testing.T) {
		r, _, backup, path, _, ctx := unreadableRepairFixture(t)
		p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
		catMust(t, e)
		replace(t, path, "another file")
		refused(t, refuseReads(t, path), r, p)
		repairBytes(t, path, []byte("another file"))
	})
	t.Run("gone", func(t *testing.T) {
		r, _, backup, path, _, ctx := unreadableRepairFixture(t)
		p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
		catMust(t, e)
		catMust(t, os.Remove(path))
		refused(t, t.Context(), r, p)
		repairAbsent(t, path)
	})
}

// A repair of a missing file has nothing in the recovery folder, so whatever
// has such a name there is not its own.
func TestMissingRepairIgnoresRecoveryFolder(t *testing.T) {
	r, cfg, backup, path, data := missingRepairFixture(t)
	p, e := previewMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	foreign := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction))
	catMust(t, os.WriteFile(foreign, []byte("foreign"), 0600))
	aside := approvedAside(t.Context(), r.catalogue, p.Transaction)
	catMust(t, confirmMissingRepair(t.Context(), r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil))
	repairBytes(t, path, data)
	repairBytes(t, foreign, []byte("foreign"))
	if aside.set() || aside.note(r, p.Transaction) != "" {
		t.Fatal("a foreign file was taken for the old one")
	}
	catMust(t, os.Remove(foreign))
	catMust(t, os.Symlink("nowhere", foreign))
	if _, e = aside.kept(r, p.Transaction); e != nil {
		t.Fatal("looked into the recovery folder", e)
	}
}

// After an interruption the repair goes on only while the file that it set
// aside is still there. Otherwise nobody would know that it was lost.
func TestUnreadableRepairProvesWhatItKept(t *testing.T) {
	for _, step := range []string{"after-repair-aside", "after-repair-link", "after-repair-history"} {
		for _, foreign := range []bool{false, true} {
			t.Run(step+"/"+strconv.FormatBool(foreign), func(t *testing.T) {
				r, cfg, backup, path, _, ctx := unreadableRepairFixture(t)
				p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
				catMust(t, e)
				fault := errors.New("synthetic interruption")
				if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
					if s == step {
						return fault
					}
					return nil
				}); !errors.Is(e, fault) {
					t.Fatal(e)
				}
				kept := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction))
				catMust(t, os.Rename(kept, kept+".elsewhere"))
				if foreign {
					catMust(t, os.WriteFile(kept, []byte("foreign"), 0600))
				}
				catMust(t, r.Close())
				r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				defer r.Close()
				e = finishExactRepair(t.Context(), r, p.Transaction, qualifiedRepairExchange, nil)
				if !errors.Is(e, errRepairHeld) {
					t.Fatal("went on without the file", e)
				}
				if foreign {
					repairBytes(t, kept, []byte("foreign"))
				}
				if step == "after-repair-aside" {
					repairAbsent(t, path)
				}
			})
		}
	}
}

// amend changes a file but none of what a listing shows.
func amend(t *testing.T, path string) []byte {
	t.Helper()
	s, e := os.Stat(path)
	catMust(t, e)
	b, e := os.ReadFile(path)
	catMust(t, e)
	b[0] ^= 1
	f, e := os.OpenFile(path, os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.Write(b)
	catMust(t, errors.Join(e, f.Close(), os.Chtimes(path, time.Time{}, s.ModTime())))
	return b
}

// What was written into the file after it was set aside is never removed, even
// if its size and date are the same.
func TestUnreadableRepairKeepsWhatWasChanged(t *testing.T) {
	for _, step := range []string{"after-repair-aside", "after-repair-aside-record", "after-repair-link", "after-repair-history", "after-repair-stage-sync"} {
		t.Run(step, func(t *testing.T) {
			r, cfg, backup, path, data, ctx := unreadableRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			fault := errors.New("synthetic interruption")
			if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
				if s == step {
					return fault
				}
				return nil
			}); !errors.Is(e, fault) {
				t.Fatal(e)
			}
			kept := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction))
			changed := amend(t, kept)
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer r.Close()
			log := captureFaultLog(t)
			e = finishExactRepair(t.Context(), r, p.Transaction, qualifiedRepairExchange, nil)
			repairBytes(t, kept, changed)
			if step != "after-repair-aside" {
				if !errors.Is(e, errRepairHeld) {
					t.Fatal("went on with a changed file", e)
				}
				return
			}
			// Before the move is recorded nobody can tell, so the file just stays.
			catMust(t, e)
			repairBytes(t, path, data)
			if !strings.Contains(log.String(), asidePath(p.Transaction)) {
				t.Fatal("the file that stays is not named", log.String())
			}
		})
	}
}

// A repair that is given up after the move makes that move lasting first.
func TestUnreadableRepairGivenUpKeepsFile(t *testing.T) {
	r, cfg, backup, path, _, ctx := unreadableRepairFixture(t)
	old, e := os.ReadFile(path)
	catMust(t, e)
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	fault := errors.New("synthetic interruption")
	stop := func(at string) acquisitionFault {
		return func(s string) error {
			if s == at {
				return fault
			}
			return nil
		}
	}
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, stop("after-repair-aside")); !errors.Is(e, fault) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(t.Context(), `UPDATE podcasts SET source_generation=source_generation+1 WHERE podcast_id=?`, testPodcastID))
	}))
	if e = finishExactRepair(t.Context(), r, p.Transaction, qualifiedRepairExchange, stop("after-aside-recovery-sync")); !errors.Is(e, fault) {
		t.Fatal("given up before the move was lasting", e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(t.Context(), cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, finishExactRepair(t.Context(), r, p.Transaction, qualifiedRepairExchange, nil))
	repairAbsent(t, path)
	repairBytes(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, unreadableName(p.Transaction)), old)
	catalogueCount(t, r.catalogue, "intents WHERE kind='repair'", 0)
}

// An extra goes on after an interruption only with a file and a record that are
// as it left them.
func TestUnreadableExtraProvesWhatItKept(t *testing.T) {
	for _, damage := range []string{"file", "record", "mark", "given up"} {
		t.Run(damage, func(t *testing.T) {
			cfg, backup, asset, original := companionRepairFixture(t)
			cfg.RepairBackupDir = backup
			path := companionRepairPath(cfg, asset)
			ctx := refuseReads(t, path)
			r, e := acquireConfiguredRoots(t.Context(), cfg, false, false, false)
			catMust(t, e)
			defer r.Close()
			req := localRequest{Archive: publicID(testPodcastID), Companion: asset, Action: "companion-repair-preview", RepairMode: "missing-exact"}
			v, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
			catMust(t, e)
			req.Action, req.Transaction, req.Token, req.Confirm = "companion-repair-confirm", v.Transaction, v.Token, true
			fault := errors.New("synthetic interruption")
			if _, e = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, func(s string) error {
				if s == "companion-repair-aside-recorded" {
					return fault
				}
				return nil
			}); !errors.Is(e, fault) {
				t.Fatal(e)
			}
			kept, want := filepath.Join(anchorDir(r.recovery), unreadableName(v.Transaction)), original
			change := `UPDATE companion_file_repairs SET authority=authority||'x'`
			switch damage {
			case "file":
				want = amend(t, kept)
				change = ""
			case "mark":
				change = `UPDATE companion_file_repairs SET authority=replace(authority,' unreadable:',' unreadable;')`
			case "given up":
				change = `UPDATE companion_file_repairs SET source_generation=source_generation+1`
			}
			if change != "" {
				catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
					_, e := tx.ExecContext(t.Context(), change)
					return e
				}))
			}
			if damage == "given up" {
				repair, e := loadCompanionFileRepair(ctx, r.catalogue, v.Transaction)
				catMust(t, e)
				if e = finishCompanionFileRepair(ctx, r, repair, qualifiedRepairExchange, func(s string) error {
					if s == "after-aside-recovery-sync" {
						return fault
					}
					return nil
				}); !errors.Is(e, fault) {
					t.Fatal("given up before the move was lasting", e)
				}
			}
			if e = reconcileCompanionFileRepair(ctx, r, v.Transaction, qualifiedRepairExchange); !errors.Is(e, errRepairHeld) {
				t.Fatal("went on", e)
			}
			repairAbsent(t, path)
			repairBytes(t, kept, want)
		})
	}
}

func TestUnreadableExtraNeedsItsApproval(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(strconv.FormatBool(present), func(t *testing.T) {
			cfg, backup, asset, _ := companionRepairFixture(t)
			cfg.RepairBackupDir = backup
			path := companionRepairPath(cfg, asset)
			r, e := acquireConfiguredRoots(t.Context(), cfg, false, false, false)
			catMust(t, e)
			defer r.Close()
			var ctx context.Context = t.Context()
			if present {
				ctx = refuseReads(t, path)
			} else {
				catMust(t, os.Remove(path))
			}
			req := localRequest{Archive: publicID(testPodcastID), Companion: asset, Action: "companion-repair-preview", RepairMode: "missing-exact"}
			v, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, os.WriteFile(path+".new", []byte("another file"), 0600))
			catMust(t, os.Rename(path+".new", path))
			req.Action, req.Transaction, req.Token, req.Confirm = "companion-repair-confirm", v.Transaction, v.Token, true
			if _, e = runLocalCompanionFileRepair(refuseReads(t, path), r, testPodcastID, req, qualifiedRepairExchange, nil); !errors.Is(e, errRepairHeld) {
				t.Fatal("repaired without approval", e)
			}
			repairBytes(t, path, []byte("another file"))
			repairAbsent(t, filepath.Join(anchorDir(r.recovery), unreadableName(v.Transaction)))
		})
	}
}

func TestMissingExtraRepairIgnoresRecoveryFolder(t *testing.T) {
	cfg, backup, asset, original := companionRepairFixture(t)
	cfg.RepairBackupDir = backup
	path := companionRepairPath(cfg, asset)
	r, e := acquireConfiguredRoots(t.Context(), cfg, false, false, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, os.Remove(path))
	req := localRequest{Archive: publicID(testPodcastID), Companion: asset, Action: "companion-repair-preview", RepairMode: "missing-exact"}
	v, e := runLocalCompanionFileRepair(t.Context(), r, testPodcastID, req, qualifiedRepairExchange, nil)
	catMust(t, e)
	foreign := filepath.Join(anchorDir(r.recovery), unreadableName(v.Transaction))
	catMust(t, os.WriteFile(foreign, []byte("foreign"), 0600))
	req.Action, req.Transaction, req.Token, req.Confirm = "companion-repair-confirm", v.Transaction, v.Token, true
	_, e = runLocalCompanionFileRepair(t.Context(), r, testPodcastID, req, qualifiedRepairExchange, nil)
	catMust(t, e)
	repairBytes(t, path, original)
	repairBytes(t, foreign, []byte("foreign"))
}

// The record beside the authority is read only as it was written, and a read
// error counts only while the look at the file still goes on.
func TestAsideRecord(t *testing.T) {
	a := asideFile{257, 1 << 30, 1<<60 + 1, -5, 0}
	for _, a.moved = range []int64{0, 1<<60 + 2} {
		if authority, got := splitAside(localRepairAuthority() + a.String()); authority != localRepairAuthority() || got != a {
			t.Fatal(authority, got)
		}
	}
	for _, rest := range []string{"", "1:2:3", "1:2:3:4:0", "1:2:3:4:", "1:2:3:4:5:6", "01:2:3:4", "0:0:0:0", "1:2:3:4 ", "x"} {
		if authority, got := splitAside(localRepairAuthority() + asideMark + rest); got.set() || validRepairAuthority(authority) {
			t.Error(rest, authority, got)
		}
	}
	_, _, _, path, _, broken := unreadableRepairFixture(t)
	d, e := os.Open(filepath.Dir(path))
	catMust(t, e)
	defer d.Close()
	f, e := inspectIntentFile(d, filepath.Base(path))
	catMust(t, e)
	defer f.close()
	ctx, cancel := context.WithCancel(broken)
	look := interruptedLook{broken.(refusedByDisk), cancel, ctx}
	if diskRefuses(look, f) {
		t.Fatal("an interrupted look was taken for a read error")
	}
}

// interruptedLook ends right after the first question for it.
type interruptedLook struct {
	refusedByDisk
	cancel context.CancelFunc
	ended  context.Context
}

func (l interruptedLook) Err() error {
	if e := l.ended.Err(); e != nil {
		return e
	}
	e := l.refusedByDisk.Err()
	l.cancel()
	return e
}
