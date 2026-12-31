package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

// fullRead is a complete read of a feed in this process, not a confirmation
// that it is unchanged. Only it can prove what the feed lists.
type fullRead struct {
	at      time.Time
	source  uint64
	partial bool // a further page could not be read, or entries were left out
}

// A read is a proof for this long. Then the feed may list more.
const leavingProof = time.Hour

const leavingRows = 20

// leavingView answers whether a podcast can be left: whether everything that
// its feed lists is archived. It is read only.
type leavingView struct {
	CSRF string
	Meta PodcastMeta
	liveView
	Read               time.Time
	Listed, WithoutAny int // entries with audio, and without
	Archived, Older    int // archived episodes, and those the feed no longer lists
	Oldest, Newest     time.Time
	Missing            []leavingGroup
	Skipped            []leavingGroup // by the operator's own filters
	Unproven           string         // why the feed counts as unread
	FailedSince        bool
	Formats, Versions  bool // the feed also offers audio that is not kept
}

type leavingGroup struct {
	Text, Detail string
	single       string // the detail if it is only one
	Rows         []explorerRow
	More         int
	Link, Next   string
	Verify       bool
	Due          bool // archived, but not verified lately
}

// Complete is true only if a recent read of the whole feed proves it.
func (v leavingView) Complete() bool {
	return v.Unproven == "" && len(v.Missing) == 0 && v.Listed > 0
}

// OnlyDue says that nothing is missing, but not all of it was verified.
func (v leavingView) OnlyDue() bool {
	return v.Unproven == "" && len(v.Missing) == 1 && v.Missing[0].Due
}
func (v leavingView) CanCheck() bool { return !v.Meta.Paused && !v.Meta.Retired && !v.Meta.Deleting }

func readLeaving(ctx context.Context, app *App, id string, now time.Time) (leavingView, error) {
	v, e := compareLeaving(ctx, app, id, now)
	if errors.Is(e, errManagementChanged) {
		// The feed was read meanwhile, so its entries are looked at once more.
		v, e = compareLeaving(ctx, app, id, now)
	}
	return v, e
}

func compareLeaving(ctx context.Context, app *App, id string, now time.Time) (leavingView, error) {
	c := app.Roots.catalogue
	items, e := loadAcceptedItems(ctx, c, id)
	if e != nil {
		return leavingView{}, e
	}
	return captureStable(ctx, c, func(ctx context.Context, s *managementCapture) (leavingView, error) {
		return captureLeaving(ctx, app, s, id, items, now)
	})
}

func captureLeaving(ctx context.Context, app *App, s *managementCapture, id string, items []acceptedItem, now time.Time) (leavingView, error) {
	v := leavingView{liveView: liveView{Observed: now, LiveSeconds: newLiveView(false).LiveSeconds}}
	p, e := readProblemArchive(ctx, app, s, id, now, true)
	if e != nil {
		return v, e
	}
	a := p.Integrity
	v.Meta, v.Archived = p.Meta, a.Owned
	v.Formats, v.Versions = len(p.Meta.AudioFormatChoices()) > 1, p.Meta.OtherVersions && !p.Meta.ExtraAudio

	// What the feed lists, and entries that are no episode here at all.
	var coverMissing bool
	unmatched, accepted, silent := 0, 0, 0
	if e = s.read(ctx, func(q *sql.Conn) error {
		listed, e := listedEpisodes(ctx, q, id)
		if e != nil {
			return e
		}
		for _, item := range items {
			if !item.audio {
				v.WithoutAny++
				continue
			}
			v.Listed++
			if listed[item.key] == "" {
				unmatched++
			}
		}
		var oldest, newest sql.NullInt64
		if e = q.QueryRowContext(ctx, `SELECT min(published),max(published) FROM episodes WHERE podcast_id=? AND availability='present'`, id).Scan(&oldest, &newest); e != nil {
			return e
		}
		v.Oldest, v.Newest = catalogueTime(oldest), catalogueTime(newest)
		if e = q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND phase='archived' AND availability!='present'`, id).Scan(&v.Older); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT image_url!='' AND cover_failures=0 AND NOT EXISTS(SELECT 1 FROM artwork_evidence a WHERE a.podcast_id=p.podcast_id),(SELECT count(*) FROM accepted_items i WHERE i.podcast_id=p.podcast_id),(SELECT count(*) FROM observations o WHERE o.podcast_id=p.podcast_id AND o.episode_id IS NULL AND o.reason='insufficient-identity' AND coalesce(o.identity_locator,'')='') FROM podcasts p WHERE podcast_id=?`, id).Scan(&coverMissing, &accepted, &silent)
	}); e != nil {
		return v, e
	}
	if accepted != len(items) {
		return v, errManagementChanged
	}

	read, ok := app.Roots.catalogue.fullReads.Load(id)
	proof, _ := read.(fullRead)
	_, _, failed := app.Heartbeat.observation(id)
	v.Read = proof.at
	switch {
	case !ok || proof.source != p.Meta.SourceGeneration:
		v.Read, v.Unproven = time.Time{}, "The feed was not read for this check yet, so new episodes may be missing from this list."
	case failed:
		v.Unproven, v.FailedSince = "The last try to read the feed failed, so this can’t be confirmed.", true
	case now.Sub(proof.at) > leavingProof || proof.at.After(now.Add(time.Minute)):
		v.Unproven = "The feed was last read completely some time ago, so new episodes may be missing from this list."
	case v.Listed == 0:
		v.Unproven = "The feed lists no episodes with audio. Some publishers empty a feed when the access ends."
	}

	page := "/podcasts/" + v.Meta.Slug
	add := func(n int, g leavingGroup, one, many string) {
		if n > 0 {
			g.Text = counted(n, one, many)
			if n == 1 && g.single != "" {
				g.Detail = g.single
			}
			v.Missing = append(v.Missing, g)
		}
	}
	// The single episodes of a group, as the episode search shows them.
	episodes := func(n int, integrity string, g leavingGroup) (leavingGroup, error) {
		if n == 0 {
			return g, nil
		}
		f := explorerFilters{Archive: v.Meta.Slug, Integrity: integrity, Sort: "date"}
		found, e := captureArchiveExplorer(ctx, s, f, id)
		if e != nil {
			return g, e
		}
		g.Rows = found.Rows[:min(len(found.Rows), leavingRows)]
		if g.More = n - len(g.Rows); g.More > 0 {
			g.Link, g.Next = f.link(), "Show all"
		}
		return g, nil
	}

	if proof.partial && v.Unproven == "" {
		v.Missing = append(v.Missing, leavingGroup{Text: "The feed could not be read completely.", Detail: "One of its pages failed, or it contains damaged entries. There may be more episodes than PodCairn can see."})
	}
	waiting := "Leave the podcast active until they are downloaded, then look here again."
	if a.Pending == 1 {
		waiting = "Leave the podcast active until it is downloaded, then look here again."
	}
	if failing := problemsOf(p.items, problemEpisode); len(failing) > 0 {
		it, tried := "them", counted(len(failing), "download failed so far.", "downloads failed so far.")
		if len(failing) == 1 {
			it = "it"
		}
		if len(failing) == a.Pending && failing[0].Cause == causeGone && commonAnswer(failing, it) != "" {
			waiting = "Unless the publisher offers " + it + " again, PodCairn can’t archive " + it + "."
		}
		waiting = strings.Join(strings.Fields(tried+" "+commonAnswer(failing, it)+" "+waiting), " ")
	}
	for _, group := range []struct {
		n         int
		integrity string
		group     leavingGroup
		one, many string
	}{
		{a.Pending, "Pending", leavingGroup{Detail: waiting}, "episode is not downloaded yet.", "episodes are not downloaded yet."},
		{a.Held, "Held", leavingGroup{Detail: "PodCairn could not establish that archiving them is safe. Open one to see why.", single: "PodCairn could not establish that archiving it is safe. Open it to see why."}, "episode is held back.", "episodes are held back."},
		{a.Missing, "Missing", leavingGroup{Detail: "They were archived, but the files are gone. While the publisher still offers them, you can repair them.", single: "It was archived, but the file is gone. While the publisher still offers it, you can repair it."}, "episode file is missing.", "episode files are missing."},
		{a.Damaged, "Damaged", leavingGroup{Detail: "While the publisher still offers the files, you can repair them.", single: "While the publisher still offers the file, you can repair it."}, "episode is damaged.", "episodes are damaged."},
		{a.Unreadable, "Unreadable", leavingGroup{Detail: "The disk or its permissions refused the last verification. PodCairn tries again after an hour, once no download and no regular verification is waiting, unless scheduled verification is off.", Verify: true}, "episode file can’t be read.", "episode files can’t be read."},
		{a.Ambiguous, "Ambiguous", leavingGroup{Detail: "Something else changed the files while PodCairn looked at them.", single: "Something else changed the file while PodCairn looked at it.", Verify: true}, "episode file is unclear.", "episode files are unclear."},
	} {
		g, e := episodes(group.n, group.integrity, group.group)
		if e != nil {
			return v, e
		}
		add(group.n, g, group.one, group.many)
	}
	details := problemDetailLink(v.Meta.Slug, "conflict", 0)
	unclear := a.Conflicts - a.DamagedEntries - silent // entries without audio are counted above
	add(unclear, leavingGroup{Detail: "The feed describes them in a way that fits more than one recording, or none for certain.", single: "The feed describes it in a way that fits more than one recording, or none for certain.", Link: details, Next: "Show details"}, "entry of the feed is unclear.", "entries of the feed are unclear.")
	add(a.DamagedEntries, leavingGroup{Detail: "Only the publisher can repair them. PodCairn can’t tell which episodes they stand for.", single: "Only the publisher can repair it. PodCairn can’t tell which episode it stands for.", Link: details, Next: "Show details"}, "entry of the feed is damaged.", "entries of the feed are damaged.")
	add(unmatched-unclear, leavingGroup{Detail: "They name audio files, but PodCairn has no episodes for them.", single: "It names an audio file, but PodCairn has no episode for it.", Link: page, Next: "Open podcast"}, "entry of the feed is not an episode here.", "entries of the feed are not episodes here.")
	if others := problemsOf(p.items, problemPublisher); len(others) > 0 {
		v.Missing = append(v.Missing, leavingGroup{Text: "The feed doesn’t fully match the archive.", Detail: "The publisher changed how episodes are identified, the feed moved, or it exceeds a limit.", Link: "/problems", Next: "Open Problems"})
	}
	add(a.ChangedAudio, leavingGroup{Detail: "Your archived originals are safe. Decide whether you want the new versions as well, while they are still offered.", single: "Your archived original is safe. Decide whether you want the new version as well, while it is still offered.", Link: page + "#choices", Next: "Decide"}, "episode has new audio from the publisher.", "episodes have new audio from the publisher.")
	add(a.RepairPending+a.CleanupPending+a.Preview+a.IntentHeld, leavingGroup{Link: page + "#status", Next: "Open podcast"}, "repair is not finished.", "repairs are not finished.")

	const extras = "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately."
	incomplete := problemDetailLink(v.Meta.Slug, "incomplete", 0)
	if a.coverFault() {
		v.Missing = append(v.Missing, leavingGroup{Text: "The cover image is damaged or missing.", Verify: true})
	} else if coverMissing || len(problemsOf(p.items, problemCover)) > 0 {
		v.Missing = append(v.Missing, leavingGroup{Text: "The cover is not downloaded yet.", Detail: commonAnswer(problemsOf(p.items, problemCover), "it")})
	}
	add(a.CompanionPending, leavingGroup{Detail: extras}, "extra is not downloaded yet.", "extras are not downloaded yet.")
	failing, them := problemsOf(p.items, problemExtra), "them"
	if len(failing) == 1 {
		them = "it"
	}
	add(a.CompanionIncomplete, leavingGroup{Detail: strings.TrimSpace(commonAnswer(failing, them) + " " + extras), Link: incomplete, Next: "Show extras"}, "extra is not complete.", "extras are not complete.")
	add(a.NoteImagesMissing, leavingGroup{Detail: "The feed names them, but their server does not deliver them.", single: "The feed names it, but its server does not deliver it."}, "picture in the show notes could not be fetched.", "pictures in the show notes could not be fetched.")
	due := a.Unchecked + a.Stale + a.CompanionUnchecked + a.CompanionStale
	if a.CoverStatus == "unchecked" || a.CoverStatus == "stale" || a.CoverStatus == "future" {
		due++
	}
	add(due, leavingGroup{Detail: "They are archived, but were not verified yet, or not lately. Verify the files to be certain that they are intact.", single: "It is archived, but was not verified yet, or not lately. Verify the files to be certain that it is intact.", Verify: true, Due: true}, "file is due for verification.", "files are due for verification.")

	if a.Skipped > 0 {
		g, e := episodes(a.Skipped, "Skipped", leavingGroup{Text: counted(a.Skipped, "episode is skipped by your filters.", "episodes are skipped by your filters.")})
		if e != nil {
			return v, e
		}
		v.Skipped = []leavingGroup{g}
	}
	return v, nil
}

func problemsOf(items []problemItem, kind string) (out []problemItem) {
	for _, i := range items {
		if i.Kind == kind {
			out = append(out, i)
		}
	}
	return out
}

func (app *App) handleLeaving(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	v, e := readLeaving(r.Context(), app, id, time.Now().UTC())
	if e != nil {
		app.unavailablePage(w, r, "The comparison of feed and archive could not be made.")
		return
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "leaving.html", v)
}

// handleLeavingCheck reads the whole feed once more, like a look for new
// episodes, but without accepting that it is merely unchanged.
func (app *App) handleLeavingCheck(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	m, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, id)
	if e != nil || m.Paused || m.Retired {
		app.managementRefusal(w, r, "This podcast is paused, so its feed can’t be read. Resume it first.", http.StatusConflict, "/podcasts/"+publicID(id)+"/leaving")
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "refresh", podcastID: id, generation: m.Generation, sourceGeneration: m.SourceGeneration, full: true}})
}

type leavingCard struct {
	CSRF, Path string
	Group      leavingGroup
}
