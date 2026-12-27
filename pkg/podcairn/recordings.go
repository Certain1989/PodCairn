package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// episodeRecording is one further recording of an episode next to its own.
type episodeRecording struct {
	ID, Title, Language, Format, Length, State string
	Size                                       int64
	Archived                                   time.Time
	Newer, Identical, Removable                bool
}

// audioChangeView states what the feeds said, without judging whether the new
// recording is a correction or only carries other advertising.
type audioChangeView struct {
	State                  string
	Seen, First            time.Time
	Changes, Nearby        int64
	PreviousLength, Length int64
	Described              bool
}

// Choice is the form value that names this change.
func (v audioChangeView) Choice(episode string) string {
	return fmt.Sprintf("%s.%d", episode, v.Seen.UnixMilli())
}
func (v audioChangeView) Open() bool { return v.State == audioChangeOpen }
func (v audioChangeView) CanKeep() bool {
	return v.State == audioChangeOpen || v.State == audioChangeDismissed
}

const episodeRecordingLimit = 100

func readEpisodeRecordings(ctx context.Context, q *sql.Conn, m *PodcastMeta, podcast, episode string) (out []episodeRecording, unarchived int, e error) {
	if e = q.QueryRowContext(ctx, `SELECT count(*) FROM supplement_roles WHERE podcast_id=? AND episode_key=? AND role='alternate' AND declaration_id IS NULL`, podcast, episode).Scan(&unarchived); e != nil {
		return nil, 0, e
	}
	rows, e := q.QueryContext(ctx, `SELECT d.declaration_id,coalesce(r.role,''),coalesce(r.attributes,'{}'),coalesce(m.format,''),coalesce(m.duration,0),coalesce(f.size,0),m.archived_at,a.asset_id IS NOT NULL,coalesce(`+companionIntegritySQL("a")+`,0),coalesce(a.sha256=e.final_sha256,0),coalesce(w.failures,0),`+removableRecordingSQL+` FROM companion_declarations d JOIN podcasts p ON p.podcast_id=d.podcast_id JOIN episodes e ON e.episode_id=d.episode_id LEFT JOIN supplement_roles r ON r.podcast_id=d.podcast_id AND r.declaration_id=d.declaration_id LEFT JOIN companion_assets a ON a.asset_id=d.current_id LEFT JOIN companion_files f ON f.asset_id=a.asset_id LEFT JOIN companion_audio m ON m.asset_id=a.asset_id LEFT JOIN companion_assets w ON w.asset_id=d.declaration_id AND w.state='pending' WHERE d.podcast_id=? AND d.episode_id=? AND d.kind='audio' ORDER BY r.role,r.position,d.declaration_id LIMIT ?`, podcast, episode, episodeRecordingLimit)
	if e != nil {
		return nil, 0, e
	}
	defer rows.Close()
	for rows.Next() {
		var v episodeRecording
		var role, attributes string
		var length int64
		var archived sql.NullInt64
		var retained, intact bool
		var failures int
		if e = rows.Scan(&v.ID, &role, &attributes, &v.Format, &length, &v.Size, &archived, &retained, &intact, &v.Identical, &failures, &v.Removable); e != nil {
			return nil, 0, e
		}
		var a supplementAttributes
		if json.Unmarshal([]byte(attributes), &a) != nil {
			return nil, 0, errCatalogue
		}
		v.Newer = role == replacementRole
		v.Title = publicTextContext(ctx, m, a.Title, "")
		if validCompanionLanguage(a.Language) {
			v.Language = publicTextContext(ctx, m, a.Language, "")
		}
		v.Archived, v.Length = catalogueTime(archived), playingTime(length)
		switch {
		case retained && intact:
			v.State = "Archived"
		case retained:
			v.State = "Archived, but the last check found a problem"
		case failures > 0:
			v.State = "The last download attempt failed; PodCairn tries again"
		case m.Paused:
			v.State = "Waiting until the podcast is resumed"
		default:
			v.State = "Waiting for download"
		}
		out = append(out, v)
	}
	return out, unarchived, rows.Err()
}

func readAudioChange(ctx context.Context, q *sql.Conn, podcast, episode string) (*audioChangeView, error) {
	var c audioChange
	e := q.QueryRowContext(ctx, `SELECT `+audioChangeColumns+` FROM audio_changes WHERE podcast_id=? AND episode_id=? AND state IN ('open','kept','dismissed')`, podcast, episode).Scan(c.fields()...)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	v := &audioChangeView{State: c.state, Seen: time.UnixMilli(c.seen).UTC(), First: catalogueTime(c.first), Changes: c.changes, PreviousLength: c.previousLength, Length: c.length, Described: c.described}
	day := audioChangeConfirmation.Milliseconds()
	e = q.QueryRowContext(ctx, `SELECT count(*) FROM audio_changes WHERE podcast_id=? AND state IN ('open','kept','dismissed') AND seen_at BETWEEN ? AND ? AND episode_id!=?`, podcast, c.seen-day, c.seen+day, episode).Scan(&v.Nearby)
	return v, e
}

type changedAudioView struct {
	ID, Title string
	Seen      time.Time
}

// Choice is the form value that names this change.
func (v changedAudioView) Choice() string { return fmt.Sprintf("%s.%d", v.ID, v.Seen.UnixMilli()) }

const changedAudioPageSize = 50

func readChangedAudio(ctx context.Context, q *sql.Conn, m *PodcastMeta, podcast string) (out []changedAudioView, total int, confirmed int64, e error) {
	if e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(max(confirmed_at),0) FROM audio_changes WHERE podcast_id=? AND state='open'`, podcast).Scan(&total, &confirmed); e != nil || total == 0 {
		return nil, 0, 0, e
	}
	rows, e := q.QueryContext(ctx, `SELECT c.episode_id,`+publisherDisplayTitleSQL+`,c.seen_at FROM audio_changes c JOIN episodes e ON e.episode_id=c.episode_id WHERE c.podcast_id=? AND c.state='open' ORDER BY c.seen_at DESC,c.episode_id LIMIT ?`, podcast, changedAudioPageSize)
	if e != nil {
		return nil, 0, 0, e
	}
	defer rows.Close()
	for rows.Next() {
		var v changedAudioView
		var title string
		var seen int64
		if e = rows.Scan(&v.ID, &title, &seen); e != nil {
			return nil, 0, 0, e
		}
		v.Title, v.Seen = episodeLabel(m, &EpisodeEntry{Title: title}), time.UnixMilli(seen).UTC()
		out = append(out, v)
	}
	return out, total, confirmed, rows.Err()
}

// handleAudioChanges applies one choice to the noted episodes of a podcast.
func (app *App) handleAudioChanges(w http.ResponseWriter, r *http.Request) {
	id, ok := app.recordingTarget(w, r)
	if !ok {
		return
	}
	back := recordingReturn(r, id)
	action, all, episodes := field(r, "action"), field(r, "all"), r.PostForm["episode"]
	var confirmed int64
	valid := action == "keep" || action == "dismiss"
	if all != "" {
		var e error
		confirmed, e = strconv.ParseInt(all, 10, 64)
		valid = valid && e == nil && confirmed > 0 && len(episodes) == 0
	}
	choices := make([]audioChoice, 0, min(len(episodes), changedAudioPageSize))
	for _, v := range episodes {
		choice, ok := parseAudioChoice(v)
		if !ok || len(choices) == changedAudioPageSize {
			valid = false
			break
		}
		choices = append(choices, choice)
	}
	if !valid {
		app.managementRefusal(w, r, badRequestText, 400, back)
		return
	}
	if all == "" && len(choices) == 0 {
		app.managementRefusal(w, r, "No episode was selected, so nothing changed.", 400, back)
		return
	}
	e := decideAudioChanges(r.Context(), app.Roots.catalogue, id, choices, confirmed, action == "keep")
	app.recordingResult(w, r, e, back)
}

// handleRemoveRecording deletes one additional recording of an episode.
func (app *App) handleRemoveRecording(w http.ResponseWriter, r *http.Request) {
	id, ok := app.recordingTarget(w, r)
	if !ok {
		return
	}
	back := recordingReturn(r, id)
	if field(r, "confirm") != "yes" {
		app.managementRefusal(w, r, "The removal was not confirmed, so nothing changed.", 400, back)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sharePodcastWait)
	unlock, ok := waitPodcast(ctx, id, podcastExclusive)
	cancel()
	e := errWriterBusy
	if ok {
		defer unlock() // at the latest
		// A confirmed removal is finished even if the browser goes away.
		e = removeRecording(context.WithoutCancel(r.Context()), app.Roots, id, field(r, "episode"), field(r, "recording"), nil)
		unlock()
	}
	app.recordingResult(w, r, e, back)
}

func (app *App) recordingTarget(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !app.requireBoundManagement(w) {
		return "", false
	}
	return app.resolve(w, r)
}

func recordingReturn(r *http.Request, id string) string {
	back := "/podcasts/" + publicID(id)
	if episode := field(r, "episode"); field(r, "from") == "episode" && validRootBinding(episode) {
		return back + "/episode/" + episode + "#other-audio"
	}
	return back + "#changed-audio"
}

func (app *App) recordingResult(w http.ResponseWriter, r *http.Request, e error, back string) {
	switch {
	case e == nil:
		actionSaved(w, r, back)
	case errors.Is(e, errWriterBusy):
		app.managementRefusal(w, r, "This podcast is downloading or being checked, so nothing changed. Try again when the current episode is finished.", 409, back)
	case errors.Is(e, errStaleSettings):
		app.managementRefusal(w, r, "This was already decided or changed again. Reload the page to see the current state.", 409, back)
	case errors.Is(e, errRecordingNotRemovable):
		app.managementRefusal(w, r, "This version cannot be removed while the podcast archives other versions too. Turn that off first.", 409, back)
	case errors.Is(e, errAcquisitionHeld):
		app.managementRefusal(w, r, "The file on disk is not the one PodCairn stored, so it was not removed.", 409, back)
	case errors.Is(e, errSettings):
		app.managementRefusal(w, r, badRequestText, 400, back)
	default:
		app.managementRefusal(w, r, "The result is not confirmed. Reload the page to see the current state.", 500, back)
	}
}
