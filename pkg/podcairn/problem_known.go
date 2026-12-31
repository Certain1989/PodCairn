package podcairn

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// knownCounts says how much of a podcast's recorded state was acknowledged.
type knownCounts struct {
	Total                                                                            int
	Gone                                                                             int // of the episodes, those that the publisher doesn't have
	Missing, Damaged, Unreadable, Ambiguous, Held, Episodes, Cover, CoverFetch, Feed int
	Extras, ExtraFiles, Identity, Publisher, Unknown, Repairs, openRepairs           int
}

func (v *knownProblems) counts() (k knownCounts) {
	if v == nil {
		return k
	}
	for _, i := range v.items {
		if i.Acknowledged.IsZero() {
			if i.Kind == problemRepair {
				k.openRepairs++
			}
			continue
		}
		k.Total++
		switch i.Kind {
		case problemFeed:
			k.Feed++
		case problemCover:
			k.CoverFetch++
		case problemEpisode:
			k.Episodes++
			if i.notOffered() {
				k.Gone++
			}
		case problemHeld:
			k.Held++
		case problemFile:
			switch i.Cause {
			case "missing":
				k.Missing++
			case "mismatch":
				k.Damaged++
			case "unreadable":
				k.Unreadable++
			default:
				k.Ambiguous++
			}
		case problemCoverFile:
			k.Cover++
		case problemExtra:
			k.Extras++
		case problemExtraFile:
			k.ExtraFiles++
		case problemIdentity:
			k.Identity++
		case problemPublisher:
			k.Publisher++
		case problemUnknown:
			k.Unknown++
		case problemRepair:
			k.Repairs++
		}
	}
	return k
}

// open is the status without what was acknowledged. Health stays as it is:
// acknowledging a problem does not make an archive complete.
func (a archiveStatus) open() archiveStatus {
	k := a.Known
	if k.Total == 0 {
		return a
	}
	for _, v := range []struct {
		count *int
		known int
	}{{&a.Missing, k.Missing}, {&a.Damaged, k.Damaged}, {&a.Unreadable, k.Unreadable}, {&a.Ambiguous, k.Ambiguous}, {&a.Held, k.Held}, {&a.Pending, k.Episodes},
		{&a.CompanionDamaged, k.ExtraFiles}, {&a.CompanionIncomplete, k.ExtraFiles + k.Extras}, {&a.Conflicts, k.Identity}, {&a.UnknownPaths, k.Unknown}} {
		*v.count = max(0, *v.count-v.known)
	}
	if k.Cover > 0 {
		a.CoverStatus = ""
	}
	if k.Repairs > 0 {
		// A held repair that waits for approval counts as both.
		a.IntentHeld, a.Preview = k.openRepairs, 0
	}
	return a
}

// matchesProblem narrows a kind to one sentence of the Problems page.
func (i problemItem) matchesProblem(kind, cause string) bool {
	if i.Kind != kind || i.Cause == causeUnknown {
		return false
	}
	if (kind == problemEpisode || kind == problemExtra || i.neverOffered()) && i.rule == "" {
		return false // only the latest of a few attempts failed so far
	}
	return cause == "" || i.Cause == cause || cause == "ambiguous" && i.Cause == "unstable"
}

func openProblems(items []problemItem, kind, cause string) (out []problemItem) {
	for _, i := range items {
		if i.Acknowledged.IsZero() && i.matchesProblem(kind, cause) {
			out = append(out, i)
		}
	}
	return out
}

// problemsSeen identifies the exact problems that a page offered.
func problemsSeen(items []problemItem) string {
	if len(items) == 0 {
		return ""
	}
	parts := make([]string, len(items))
	for n, i := range items {
		parts[n] = i.Subject + "\x00" + i.Cause
	}
	slices.Sort(parts)
	return catalogueDigest([]byte(strings.Join(parts, "\x01")))
}

var errProblemsChanged = errors.New("problems changed since they were shown")

// setAcknowledged records or withdraws the operator's acknowledgement, and
// brings the lasting problems in line within the same transaction, so that the
// banner, the menu and the next notification agree at once.
func setAcknowledged(ctx context.Context, c *catalogue, id, kind, cause, seen string, undo bool, now time.Time) error {
	return acknowledgeWith(ctx, c, id, kind, cause, seen, undo, now, func(*sql.Tx, []problemItem) error { return nil })
}

// askAgain lets the missing recordings that the operator saw be asked for at once.
// They are acknowledged with that: if they are still missing, there is nothing
// more to do, and refused access is raised again.
func askAgain(ctx context.Context, c *catalogue, id, seen string, now time.Time) error {
	return acknowledgeWith(ctx, c, id, problemEpisode, causeGone, seen, false, now, func(tx *sql.Tx, items []problemItem) error {
		// The end of time stands for an answer that counts no more, see
		// goneEpisodeSQL. The next one takes its place. Since when the server has
		// been answering like that, and the download failing, stays as it is.
		for _, i := range items {
			if _, e := tx.ExecContext(ctx, `UPDATE server_answers SET last_at=253402300799999 WHERE podcast_id=? AND kind=? AND subject=?`, id, i.Kind, i.Subject); e != nil {
				return e
			}
		}
		// Another recording may have made the podcast wait. What the server
		// itself asked for is kept apart and still holds.
		_, e := tx.ExecContext(ctx, `DELETE FROM upstream_retry WHERE podcast_id=? AND operation='media'`, id)
		return e
	})
}

// acknowledgedHere are the items of a line with Undo. Missing recordings have
// a line apart from the others, with their cause.
func acknowledgedHere(items []problemItem, kind, cause string) (out []problemItem) {
	for _, i := range items {
		if i.Kind == kind && !i.Acknowledged.IsZero() && i.notOffered() == (cause == causeGone) {
			out = append(out, i)
		}
	}
	return out
}

var acknowledgementRun = rand.Text()

// usedTimes are those of acknowledgements that a page of this run can have
// shown, also if they are gone by now. No other one gets the same time.
type usedTimes struct {
	mu    sync.Mutex
	times map[int64]bool
}

var acknowledgementTimes = usedTimes{times: map[int64]bool{}}

// keep comes before any change to the acknowledgements of a podcast.
func (u *usedTimes) keep(ctx context.Context, tx *sql.Tx, podcast string) error {
	rows, e := tx.QueryContext(ctx, `SELECT DISTINCT acknowledged_at FROM acknowledged_problems WHERE podcast_id=?`, podcast)
	if e != nil {
		return e
	}
	defer rows.Close()
	u.mu.Lock()
	defer u.mu.Unlock()
	for rows.Next() {
		var at int64
		if e = rows.Scan(&at); e != nil {
			return e
		}
		u.times[at] = true
	}
	return rows.Err()
}

// unused is now, or the next moment if the clock was corrected or the last
// decision was just made.
func (u *usedTimes) unused(now time.Time) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	at := now.UnixMilli()
	for u.times[at] {
		at++
	}
	u.times[at] = true
	return at
}

// acknowledgedSeen identifies these acknowledgements, whatever the server
// answers meanwhile. One that was withdrawn and made again is another one: within
// one run no time is used twice, and a page of an earlier run is out of date.
func acknowledgedSeen(items []problemItem) string {
	parts := make([]string, len(items))
	for n, i := range items {
		parts[n] = acknowledgementRun + i.Subject + "\x00" + strconv.FormatInt(i.Acknowledged.UnixMilli(), 10)
	}
	if len(parts) == 0 {
		return ""
	}
	slices.Sort(parts)
	return catalogueDigest([]byte(strings.Join(parts, "\x01")))
}

// undoAcknowledged withdraws the acknowledgements that the operator saw.
func undoAcknowledged(ctx context.Context, tx *sql.Tx, id, kind, cause, seen string, now time.Time) error {
	v, e := readKnownProblems(ctx, tx, id, now)
	if e != nil {
		return e
	}
	if v == nil {
		v = &knownProblems{}
	}
	shown := acknowledgedHere(v.items, kind, cause)
	if seen != acknowledgedSeen(shown) {
		return errProblemsChanged
	}
	withdraw, extras := map[string]bool{}, map[[2]string]bool{}
	for _, i := range shown {
		withdraw[i.Subject] = true
		extras[[2]string{i.Episode, i.extra}] = kind == problemExtra
	}
	for _, i := range v.items {
		// An extra may be listed because another address of it was acknowledged.
		if i.Kind == problemExtra && extras[[2]string{i.Episode, i.extra}] {
			withdraw[i.Subject] = true
		}
	}
	for subject := range withdraw {
		if _, e = tx.ExecContext(ctx, `DELETE FROM acknowledged_problems WHERE podcast_id=? AND kind=? AND subject=?`, id, kind, subject); e != nil {
			return e
		}
	}
	return nil
}

func acknowledgeWith(ctx context.Context, c *catalogue, id, kind, cause, seen string, undo bool, now time.Time, also func(*sql.Tx, []problemItem) error) error {
	if !slices.Contains(problemKinds, kind) {
		return errSettings
	}
	return c.writeLook(ctx, func(tx *sql.Tx, s notificationSettings) error {
		if e := acknowledgementTimes.keep(ctx, tx, id); e != nil {
			return e
		}
		var items []problemItem
		if undo {
			if e := undoAcknowledged(ctx, tx, id, kind, cause, seen, now); e != nil {
				return e
			}
		} else {
			known := &knownProblems{}
			acknowledged, e := readAcknowledgements(ctx, tx, id)
			if e != nil {
				return e
			}
			if known.items, e = readProblemItems(ctx, tx, id, now); e != nil {
				return e
			}
			matchAcknowledgements(known, acknowledged)
			items = openProblems(known.items, kind, cause)
			if len(items) == 0 || seen != problemsSeen(items) {
				return errProblemsChanged
			}
			at := acknowledgementTimes.unused(now)
			for _, i := range items {
				if _, e = tx.ExecContext(ctx, `INSERT INTO acknowledged_problems(podcast_id,kind,subject,cause,acknowledged_at) VALUES(?,?,?,?,?) ON CONFLICT(podcast_id,kind,subject) DO UPDATE SET cause=excluded.cause,acknowledged_at=excluded.acknowledged_at`, id, i.Kind, i.Subject, i.Cause, at); e != nil {
					return e
				}
			}
		}
		if e := also(tx, items); e != nil {
			return e
		}
		return observePodcastNotifications(ctx, tx, s, id, now)
	})
}

// handleKnownProblem serves the buttons Acknowledge, Undo and Try again.
func (app *App) handleKnownProblem(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	back, action := "/problems#"+publicID(id), field(r, "action")
	if action == "retry" {
		app.handleAskAgain(w, r, id, back)
		return
	}
	if action != "acknowledge" && action != "undo" {
		app.managementRefusal(w, r, badRequestText, http.StatusBadRequest, back)
		return
	}
	if e := setAcknowledged(r.Context(), app.Roots.catalogue, id, field(r, "kind"), field(r, "cause"), field(r, "seen"), action == "undo", time.Now()); e != nil {
		app.refuseKnownProblem(w, r, e, back)
		return
	}
	actionSaved(w, r, back)
}

// handleAskAgain asks for missing recordings with a look at the feed, which may
// have a new address for them.
func (app *App) handleAskAgain(w http.ResponseWriter, r *http.Request, id, back string) {
	m, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, id)
	if e != nil || m.Paused {
		app.managementRefusal(w, r, "This podcast is paused or needs a look first, so nothing was changed.", http.StatusConflict, back)
		return
	}
	release, ok := app.scheduler.reserve()
	if !ok {
		app.managementRefusal(w, r, "PodCairn is busy, so nothing was changed. Try again shortly.", http.StatusServiceUnavailable, back)
		return
	}
	defer release()
	if e = askAgain(r.Context(), app.Roots.catalogue, id, field(r, "seen"), time.Now()); e != nil {
		app.refuseKnownProblem(w, r, e, back)
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "refresh", podcastID: id, generation: m.Generation, sourceGeneration: m.SourceGeneration, placed: true}})
}

func (app *App) refuseKnownProblem(w http.ResponseWriter, r *http.Request, e error, back string) {
	switch {
	case errors.Is(e, errSettings):
		app.managementRefusal(w, r, badRequestText, http.StatusBadRequest, back)
	case errors.Is(e, errProblemsChanged):
		app.managementRefusal(w, r, "This problem has changed since the page was shown, so nothing was changed. Look at it again.", http.StatusConflict, back)
	case errors.Is(e, errWriterBusy):
		app.managementRefusal(w, r, "PodCairn is busy with this podcast right now, so nothing was changed. Try again in a moment.", http.StatusConflict, back)
	default:
		app.managementRefusal(w, r, "It is not certain that this was saved. Reload the page and look before you try again.", http.StatusInternalServerError, back)
	}
}

// answerText says what stands in the way of a download, as precisely as it is
// known. it is the thing that was asked for.
func answerText(cause string, status int, it string) string {
	server := "The publisher’s server "
	missing, address := it+" doesn’t exist", "the address of "+it+": it is not encrypted, or it is not a public one."
	switch it {
	case "it":
		address = "its address: it is not encrypted, or it is not a public one."
	case "them":
		missing, address = "they don’t exist", "their addresses: they are not encrypted, or they are not public ones."
	}
	switch cause {
	case causeRefused:
		return fmt.Sprintf(server+"refuses access to %s (HTTP %d).", it, status)
	case causeGone:
		return fmt.Sprintf(server+"says that %s (HTTP %d).", missing, status)
	case causeServer:
		if status == http.StatusTooManyRequests {
			return server + "asks for fewer requests (HTTP 429)."
		}
		return fmt.Sprintf(server+"reports a fault of its own (HTTP %d).", status)
	case causeBlocked:
		return "PodCairn may not use " + address
	case causeFailing:
		return "There is no usable answer so far. The connection failed, for example, or the podcast’s address or login was changed since."
	}
	if status != 0 {
		return fmt.Sprintf(server+"does not deliver %s (HTTP %d).", it, status)
	}
	return ""
}

// commonAnswer is empty when the causes differ.
func commonAnswer(items []problemItem, it string) string {
	if len(items) == 0 || slices.ContainsFunc(items, func(i problemItem) bool { return i.Cause != items[0].Cause || i.status != items[0].status }) {
		return ""
	}
	return answerText(items[0].Cause, items[0].status, it)
}

// describeKnown is one sentence per kind of acknowledged problem.
func (p *problemArchive) describeKnown() (out []problemSentence) {
	page := "/podcasts/" + p.Meta.Slug
	for _, kind := range problemKinds {
		items := acknowledgedHere(p.items, kind, "")
		var last time.Time
		for _, i := range items {
			if i.Acknowledged.After(last) {
				last = i.Acknowledged
			}
		}
		if len(items) == 0 {
			continue
		}
		n, answer := len(items), ""
		var text string
		switch kind {
		case problemFeed:
			text, answer = "The feed can’t be read.", commonAnswer(items, "it")
		case problemCover:
			text, answer = "The cover can’t be downloaded.", commonAnswer(items, "it")
		case problemEpisode:
			if text, answer = counted(n, "episode can’t be downloaded.", "episodes can’t be downloaded."), commonAnswer(items, "them"); n == 1 {
				answer = commonAnswer(items, "it")
			}
		case problemHeld:
			text = counted(n, "episode is held back.", "episodes are held back.")
		case problemFile:
			text = counted(n, "episode file is damaged, missing or unclear.", "episode files are damaged, missing or unclear.")
		case problemCoverFile:
			text = "The cover image is damaged or missing."
		case problemExtra:
			if text, answer = counted(n, "extra can’t be downloaded.", "extras can’t be downloaded."), commonAnswer(items, "them"); n == 1 {
				answer = commonAnswer(items, "it")
			}
		case problemExtraFile:
			text = counted(n, "extra file is damaged or missing.", "extra files are damaged or missing.")
		case problemIdentity:
			text = counted(n, "episode identity is unclear.", "episode identities are unclear.")
		case problemPublisher:
			text = "The feed doesn’t fully match the archive."
		case problemUnknown:
			text = counted(n, "file is unknown.", "files are unknown.")
		case problemRepair:
			text = counted(n, "repair waits for you.", "repairs wait for you.")
		}
		s := problemSentence{Known: true, Shown: acknowledgedSeen(items), Kind: kind, Text: text, Detail: answer, At: recordedTime(last, "")}
		if n == 1 && items[0].Episode != "" {
			s.Link, s.Next = page+"/episode/"+items[0].Episode, "Open episode"
			if title := p.titles[items[0].Episode]; title != "" {
				if s.Text = "“" + title + "”: " + s.Text; kind == problemEpisode {
					s.Text = "“" + title + "” can’t be downloaded."
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// readProblemTitles names the episodes of kinds with a single problem.
func readProblemTitles(ctx context.Context, q *sql.Conn, m *PodcastMeta, items []problemItem) (map[string]string, error) {
	type group struct {
		kind  string
		known bool
	}
	single := map[group][]string{}
	for _, i := range items {
		if i.Episode != "" && (i.rule != "" || !i.Acknowledged.IsZero()) {
			key := group{i.Kind, !i.Acknowledged.IsZero()}
			if len(single[key]) < 2 {
				single[key] = append(single[key], i.Episode)
			}
		}
	}
	titles := map[string]string{}
	for _, episodes := range single {
		if len(episodes) != 1 || titles[episodes[0]] != "" {
			continue
		}
		var title string
		if e := q.QueryRowContext(ctx, `SELECT `+publisherDisplayTitleSQL+` FROM episodes e WHERE e.episode_id=?`, episodes[0]).Scan(&title); e != nil {
			return nil, e
		}
		titles[episodes[0]] = episodeLabel(m, &EpisodeEntry{Title: title})
	}
	return titles, nil
}
