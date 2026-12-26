package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Retirement is part of the existing versioned subscription settings. Paused
// is persisted as well, so the acquisition predicate never selects a retired
// podcast. Retired subscriptions retain every identity, claim and media file.
func setRetirement(m *PodcastMeta, retired bool) bool {
	if m.Retired == retired {
		return false
	}
	m.Retired, m.Paused = retired, retired
	return true
}

func (app *App) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		changed, e := changeExpected(r.Context(), app.Roots, id, expected, func(m *PodcastMeta) (bool, error) { return setRetirement(m, true), nil })
		if errors.Is(e, errWriterBusy) {
			return false, savePauseWhileBusy(r.Context(), app.Roots, id, true, true, &expected)
		}
		return changed, e
	})
}

// handleStop pauses the subscription and drops the download in progress. The
// partial file is private scratch; the episode returns to pending.
func (app *App) handleStop(w http.ResponseWriter, r *http.Request) {
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		m, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, id)
		if e != nil {
			return false, e
		}
		if e = savePauseWhileBusy(r.Context(), app.Roots, id, true, m.Retired, &expected); e != nil {
			return false, e
		}
		app.scheduler.cancelPodcast(id)
		// Show the settled state when the download ends promptly.
		wait, cancel := context.WithTimeout(r.Context(), stopWait)
		defer cancel()
		if unlock, ok := waitPodcast(wait, id, podcastExclusive); ok {
			unlock()
		}
		slog.Info("download stopped by the operator", "podcast", publicID(id))
		return false, nil
	})
}

const stopWait = 4 * time.Second

func (app *App) handleResubscribe(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	app.editExpected(w, r, func(m *PodcastMeta) (bool, error) { return setRetirement(m, false), nil })
	if app.scheduler != nil {
		app.scheduler.pollChanged()
	}
}

// Empty-only removal does not delete any filesystem object. Even the empty
// directory name remains reserved. This avoids a cross-filesystem transaction
// and permits removing a never-acquired test subscription without disturbing
// archive ownership or modifying the immutable-owned-claim triggers.
func removeEmptySubscription(ctx context.Context, r *archiveRoots, id string, generation uint64) error {
	unlock, ok := claimPodcast(ctx, id)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if !m.Retired || !m.Paused || m.Generation != generation || m.Invalid {
		return errSettings
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return e
	}
	d, e := r.openMediaDirectory(folder)
	if e != nil {
		return e
	}
	defer d.Close()
	rootMount, e := mountIdentity(r.media)
	dirMount, de := mountIdentity(d)
	var st unix.Stat_t
	if e != nil || de != nil || rootMount != dirMount || unix.Fstat(int(d.Fd()), &st) != nil || st.Uid != uint32(unix.Geteuid()) {
		return errUnsafePath
	}
	names, e := d.Readdirnames(1)
	if e != io.EOF || len(names) != 0 {
		return errOccupied
	}
	// Empty-only removal is not authority to discard a protected namespace.

	private, e := protectedDirectory(ctx, r, id, false)
	if e == nil {
		private.Close()
		return errAcquisitionHeld
	}
	if !errors.Is(e, unix.ENOENT) {
		return e
	}

	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var eligible bool
		e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE p.podcast_id=? AND p.generation=? AND p.paused=1 AND p.retired=1 AND p.held_reason IS NULL AND f.exact_name=? AND f.reason='owned' AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=f.claim_key) AND NOT EXISTS(SELECT 1 FROM path_claims c WHERE c.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=p.podcast_id AND (e.phase NOT IN ('pending','skipped') OR e.final_sha256 IS NOT NULL OR EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) OR EXISTS(SELECT 1 FROM repair_history h WHERE h.episode_id=e.episode_id))))`, id, generation, folder).Scan(&eligible)
		if e != nil {
			return e
		}
		if !eligible {
			return errAcquisitionHeld
		}

		var retained bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE podcast_id=? AND state='retained')`, id).Scan(&retained); e != nil {
			return e
		}
		if retained {
			return errAcquisitionHeld
		}

		var pending bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_intents WHERE podcast_id=?)`, id).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return errAcquisitionHeld
		}

		for _, q := range []string{`DELETE FROM accepted_items WHERE podcast_id=?`, `DELETE FROM observations WHERE podcast_id=?`, `DELETE FROM private_locators WHERE podcast_id=?`, `DELETE FROM episodes WHERE podcast_id=?`} {
			if _, e = tx.ExecContext(ctx, q, id); e != nil {
				return e
			}
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE folder_claims SET podcast_id=NULL,reason='unknown' WHERE podcast_id=? AND reason='owned'`, id)); e != nil {
			return e
		}

		if e := deleteRSSScope(ctx, tx, id); e != nil {
			return e
		}

		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM podcasts WHERE podcast_id=? AND generation=?`, id, generation))
	})
}
func (app *App) handleRemoveEmpty(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	gen, e := strconv.ParseUint(field(r, "generation"), 10, 64)
	if e != nil || field(r, "confirm") != "remove-empty" {
		http.Error(w, "Tick the confirmation, then try again.", 400)
		return
	}
	if e = removeEmptySubscription(r.Context(), app.Roots, id, gen); e != nil {
		http.Error(w, "Only an unsubscribed podcast without files or unfinished work can be removed. Nothing was deleted.", 409)
		return
	}
	app.scheduler.cancelPodcast(id)
	app.scheduler.noteNativeRemoval(id)
	app.Heartbeat.Forget(id)
	actionSaved(w, r, "/")
}

func (app *App) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.Error(w, "This podcast can’t be deleted with its files, because the database is from an earlier version.", 409)
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	gen, e := strconv.ParseUint(field(r, "generation"), 10, 64)
	count, ce := strconv.Atoi(field(r, "owned"))
	if e != nil || ce != nil || count < 0 || field(r, "confirm") != "DELETE" {
		http.Error(w, "Type DELETE to confirm. Nothing was deleted.", 400)
		return
	}
	companionCount := 0
	if value := field(r, "companion-files"); value != "" {
		companionCount, ce = strconv.Atoi(value)
		if ce != nil || companionCount < 0 {
			http.Error(w, "The page is out of date. Reload it before you delete.", 400)
			return
		}
	}
	mode := field(r, "mode")
	retire := mode == "retire-delete"
	if mode != "" && !retire {
		http.Error(w, badRequestText, 400)
		return
	}
	m, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, id)
	retirementMatches := (retire && !m.Retired) || (!retire && m.Retired && m.Paused)
	if e != nil || !retirementMatches || m.Invalid || m.Generation != gen {
		http.Error(w, "The podcast changed in the meantime or needs a look first. Reload the page before you delete.", 409)
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "delete", podcastID: id, generation: gen, deleteOwned: count, deleteRetire: retire, deleteCompanionFiles: companionCount}})
}
