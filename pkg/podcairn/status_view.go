package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"html/template"
	"slices"
	"strings"
	"time"
)

// statusLine is the one plain sentence a page shows for a podcast or an
// episode. Kind selects color and picture, which never carry meaning alone.
type statusLine struct {
	Kind, Text string
	Link, Next string // where the owner can act on it, if there is anything to do
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// coverFault excludes covers that merely wait for a verification.
func (a *archiveStatus) coverFault() bool {
	switch a.CoverStatus {
	case "", "verified", "unchecked", "stale", "future":
		return false
	}
	return true
}

// Bar is the class of the progress bar. Green is reserved for an archive
// that is complete and has nothing to report.
func (a *archiveStatus) Bar() string {
	switch {
	case a.Health == "Healthy":
		return "done"
	case a.Downloading > 0:
		return ""
	}
	return "idle"
}

// restoredLogins came back with a backup and wait for an approval.
func (a *archiveStatus) restoredLogins() int { return a.Choices - a.ChangedAudio }

// needsOwner reports recorded evidence that stays until someone acts. Work
// that PodCairn repeats by itself, such as retries, is not included.
func (a *archiveStatus) needsOwner() bool {
	return a.coverFault() || a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.Held+a.Conflicts-a.DamagedEntries+a.UnknownPaths+a.IntentHeld+a.Preview+a.CompanionDamaged+a.Choices > 0
}

// podcastStatusLine names the most important recorded state. It says that
// all is fine only when the archive health says so.
func podcastStatusLine(m *PodcastMeta, a *archiveStatus, feedFailed bool) statusLine {
	page := "/podcasts/" + m.Slug
	episodes := func(integrity string) string {
		return explorerFilters{Archive: m.Slug, Integrity: integrity, Sort: "date"}.link()
	}
	if m.Deleting {
		return statusLine{Kind: "warn", Text: "Being deleted"}
	}
	if a == nil {
		return statusLine{Kind: "wait", Text: "Status not available"}
	}
	all, open := *a, a.open()
	a, feedFailed = &open, feedFailed && a.Known.Feed == 0
	switch broken := a.Missing + a.Damaged + a.Unreadable; {
	case broken > 0 && broken == a.Missing:
		return statusLine{"bad", counted(broken, "episode file is missing", "episode files are missing"), episodes("Missing"), nextOf("See the problem", a.Missing, all.Missing)}
	case broken > 0 && broken == a.Damaged:
		return statusLine{"bad", counted(broken, "damaged episode", "damaged episodes"), episodes("Damaged"), nextOf("See the problem", a.Damaged, all.Damaged)}
	case broken > 0 && broken == a.Unreadable:
		return statusLine{"bad", counted(broken, "episode file can’t be read", "episode files can’t be read"), episodes("Unreadable"), nextOf("See the problem", a.Unreadable, all.Unreadable)}
	case broken > 0:
		return statusLine{"bad", counted(broken, "", "episodes are damaged or missing"), page + "#status", "See the problems"}
	case a.coverFault():
		return statusLine{"bad", "The cover image is damaged or missing", page + "#status", "See the problem"}
	case a.CompanionDamaged > 0:
		return statusLine{"bad", counted(a.CompanionDamaged, "extra file is damaged or missing", "extra files are damaged or missing"), problemDetailLink(m.Slug, "companion-damaged", 0), nextOf("See the problem", a.CompanionDamaged, all.CompanionDamaged)}
	case a.Held > 0:
		return statusLine{"warn", counted(a.Held, "episode is held back", "episodes are held back"), episodes("Held"), nextOf("See why", a.Held, all.Held)}
	case a.needsOwner() && a.Choices == 0:
		return statusLine{"warn", "Needs a look", page + "#status", "See why"}
	case a.ChangedAudio > 0:
		return statusLine{"ask", counted(a.ChangedAudio, "episode has new audio from the publisher", "episodes have new audio from the publisher"), page + "#choices", "Decide"}
	case a.restoredLogins() > 0:
		return statusLine{"ask", counted(a.restoredLogins(), "restored login waits for your approval", "restored logins wait for your approval"), page + "/distribution", "Review logins"}
	case m.Retired:
		return statusLine{Kind: "idle", Text: "Unsubscribed"}
	case m.Paused && a.Downloading > 0:
		return statusLine{Kind: "busy", Text: "Pausing after this episode"}
	case m.Paused:
		return statusLine{Kind: "idle", Text: "Paused"}
	case feedFailed:
		return statusLine{Kind: "warn", Text: "The feed can’t be reached"}
	case a.Downloading > 0:
		return statusLine{Kind: "busy", Text: "Downloading"}
	case a.Pending > 0:
		return statusLine{Kind: "wait", Text: "Waiting to download"}
	case a.RepairPending+a.CleanupPending > 0:
		return statusLine{Kind: "busy", Text: "Finishing a repair"}
	case a.CompanionPending > 0:
		return statusLine{Kind: "busy", Text: "Fetching extras"}
	case a.Known.Total > a.Known.Gone:
		return statusLine{Kind: "wait", Text: "Archived, with " + counted(a.Known.Total-a.Known.Gone, "acknowledged problem", "acknowledged problems")}
	case a.Known.Gone > 0:
		return statusLine{Kind: "wait", Text: "Archived, but " + counted(a.Known.Gone, "recording is not available", "recordings are not available")}
	case a.CompanionIncomplete > 0:
		return statusLine{Kind: "wait", Text: "Archived, some extras are missing"}
	case a.Health == "Healthy":
		return statusLine{Kind: "fine", Text: "All fine"}
	case a.Eligible == 0:
		return statusLine{Kind: "idle", Text: "Nothing to archive yet"}
	case a.Unchecked+a.CompanionUnchecked > 0 || a.CoverStatus == "unchecked":
		return statusLine{Kind: "wait", Text: "Archived, not verified yet"}
	case a.Health == "Stale":
		return statusLine{Kind: "wait", Text: "Archived, verification is due"}
	}
	return statusLine{Kind: "wait", Text: "Archived, status incomplete"}
}

// episodeStatusLine puts the recorded integrity of one episode into words.
func episodeStatusLine(integrity string) statusLine {
	switch integrity {
	case "Verified":
		return statusLine{Kind: "fine", Text: "Archived"}
	case "Unchecked":
		return statusLine{Kind: "wait", Text: "Archived, not verified yet"}
	case "Stale":
		return statusLine{Kind: "wait", Text: "Archived, verification is due"}
	case "Missing":
		return statusLine{Kind: "bad", Text: "File is missing"}
	case "Damaged":
		return statusLine{Kind: "bad", Text: "Damaged"}
	case "Unreadable":
		return statusLine{Kind: "bad", Text: "File can’t be read"}
	case "Ambiguous":
		return statusLine{Kind: "warn", Text: "File is unclear"}
	case "Held":
		return statusLine{Kind: "warn", Text: "Held back"}
	case "Skipped":
		return statusLine{Kind: "skip", Text: "Skipped by your filters"}
	case "Pending":
		return statusLine{Kind: "wait", Text: "Waiting to download"}
	}
	return statusLine{Kind: "wait", Text: integrity}
}

// originalFile tells what the last recorded check says about an archived file.
func originalFile(integrity string) string {
	switch integrity {
	case "Verified":
		return "Unchanged since it was archived"
	case "Unchecked":
		return "Archived; not verified yet"
	case "Stale":
		return "Unchanged at the last check; verification is due"
	case "Missing":
		return "Missing at the last check"
	case "Damaged":
		return "Different from the archived file at the last check"
	case "Unreadable":
		return "Could not be read at the last check"
	case "Ambiguous":
		return "Unclear after the last check"
	}
	return "Archived"
}

func (v PodcastView) Status() statusLine {
	return podcastStatusLine(&v.Meta, v.Integrity, v.Failed)
}
func (v PodcastDetailView) Status() statusLine {
	s := podcastStatusLine(&v.Meta, v.Integrity, v.Failed)
	if s.Link == "/podcasts/"+v.Meta.Slug+"#status" {
		s.Link = "/problems" // this page already is the place the card points to
	}
	return s
}

// FilterDate is the first day that is not skipped.
func (v PodcastDetailView) FilterDate() time.Time { return *v.Meta.DownloadAfter }

func (e EpisodeView) Status() statusLine {
	if e.Downloading {
		return statusLine{Kind: "busy", Text: "Downloading now"}
	}
	return episodeStatusLine(e.State)
}

// readNeedsOwner counts podcasts, and the installation itself, with recorded
// evidence that waits for the owner. It reads two small partial indexes and
// can lag behind a page that derives the same state for every podcast.
func readNeedsOwner(ctx context.Context, q *sql.Conn) (n int, e error) {
	e = q.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT scope FROM notification_incidents WHERE `+openIncidentSQL+` AND rule NOT IN ('quiet','summary') UNION SELECT podcast_id FROM (`+waitingDecisionsSQL+`))`).Scan(&n)
	return n, e
}

const needsOwnerWait = 250 * time.Millisecond

// needsOwner supplies the number in the menu. A page never fails or waits
// noticeably for it: without a prompt answer it shows the last known number.
func (app *App) needsOwner(ctx context.Context) (n int) {
	if app.Roots == nil || app.Roots.catalogue == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, needsOwnerWait)
	defer cancel()
	if app.Roots.catalogue.read(ctx, func(q *sql.Conn) (e error) {
		n, e = readNeedsOwner(ctx, q)
		return e
	}) != nil {
		return int(app.ownerCount.Load())
	}
	app.ownerCount.Store(int64(n))
	return n
}

// recordedTime shows UTC. The management script rewrites it to the reader's
// own time zone, so the zone is only missing where that has happened.
func recordedTime(t time.Time, missing string) template.HTML {
	if t.IsZero() {
		return template.HTML(template.HTMLEscapeString(missing))
	}
	t = t.UTC()
	return template.HTML(`<time datetime="` + t.Format("2006-01-02T15:04:05Z") + `">` + t.Format("2006-01-02 15:04 UTC") + `</time>`)
}

// Values passed to the partial templates of a list entry.
type (
	podcastCard struct {
		Page    HomeData
		Podcast PodcastView
	}
	problemCard struct {
		CSRF    string
		Podcast problemArchive
	}
	changeGuard struct {
		CSRF string
		Meta PodcastMeta
	}
	labelLink struct {
		Name, Link string
		Selected   bool
	}
)

// labelLinks offers the labels as links, once there is any label.
func labelLinks(options []labelOption, link func(id string) string) (out []labelLink) {
	if !slices.ContainsFunc(options, func(o labelOption) bool { return o.ID != "" && o.ID != "unlabelled" }) {
		return nil
	}
	for _, o := range options {
		out = append(out, labelLink{o.Name, link(o.ID), o.Selected})
	}
	return out
}

// summarize adds up a list that shows the whole archive.
func (v *HomeData) summarize() {
	var sum archiveStatus
	covers := 0
	for _, list := range [][]PodcastView{v.Podcasts, v.Retired} {
		for _, p := range list {
			if p.Integrity == nil {
				return
			}
			a := p.Integrity.open()
			sum.Owned += a.Owned
			sum.Bytes += a.Bytes
			sum.Missing += a.Missing
			sum.Damaged += a.Damaged
			sum.Unreadable += a.Unreadable
			sum.Held += a.Held
			sum.CompanionDamaged += a.CompanionDamaged
			sum.Choices += a.Choices
			sum.ChangedAudio += a.ChangedAudio
			sum.Ambiguous += a.Ambiguous + a.Conflicts + a.UnknownPaths + a.IntentHeld + a.Preview
			if a.coverFault() {
				covers++
			}
		}
	}
	v.Totals = counted(len(v.Podcasts)+len(v.Retired), "podcast", "podcasts") + " · " + counted(sum.Owned, "episode", "episodes") + " archived · " + formatSize(sum.Bytes)
	for _, part := range []struct {
		n         int
		one, many string
	}{
		{sum.Damaged, "damaged episode", "damaged episodes"},
		{sum.Missing, "missing episode file", "missing episode files"},
		{sum.Unreadable, "unreadable episode file", "unreadable episode files"},
		{covers, "missing or damaged cover", "missing or damaged covers"},
		{sum.CompanionDamaged, "missing or damaged extra", "missing or damaged extras"},
		{sum.Held, "episode held back", "episodes held back"},
		{sum.ChangedAudio, "episode with new audio", "episodes with new audio"},
		{sum.restoredLogins(), "restored login to approve", "restored logins to approve"},
		{sum.Ambiguous, "unclear file or episode", "unclear files or episodes"},
	} {
		if part.n > 0 {
			v.waiting = append(v.waiting, counted(part.n, part.one, part.many))
		}
	}
}

// Attention is empty when nothing waits for the owner.
func (v HomeData) Attention() string {
	switch {
	case len(v.waiting) > 0:
		return strings.Join(v.waiting, ", ")
	case v.NeedsOwner > 0:
		return "something that does not solve itself"
	}
	return ""
}

// States of a started action that need more than one word.
const (
	verificationJob   = "Verification"
	jobDeferred       = "publisher-wait"
	deletionStopped   = "deletion-stopped"
	deletionContinues = "deletion-continues"
)

var plainWords = map[string]string{
	"active": "active", "paused": "paused", "retired": "unsubscribed", "deleting": "being deleted",
	"pending": "Waiting to download", "skipped": "Skipped by your filters", "acquiring": "Downloading", "prepared": "Downloaded, being checked", "archived": "Archived", "held": "Held back",
	"present": "Yes", "absent": "No longer", "unknown": "Not known",
	"incomplete": "Not complete", "retained": "Kept", "not-recorded": "None",
	"eligible": "Can be offered", "ineligible": "Can’t be offered", "disabled": "Turned off",
	"artwork": "Picture", "chapters": "Chapters", "chapter-art": "Chapter pictures", noteImageKind: "Pictures in the show notes", "transcript": "Transcript", "audio": "Other audio", "notes": "Show notes", "wavpack-correction": "WavPack correction file",
	"refresh": "looking for new episodes", "verify": "verifying files", "pause": "pausing downloads", "resume": "resuming downloads",
	"feed": "Reading the feed", "media": "Downloading audio", "cover": "Downloading the cover", "server": "The publisher’s server", "companion": "Downloading extras",
	"queued": "Waiting to start", "running": "Running", "complete": "Finished", "degraded": "Finished, with problems", "cancelled": "Cancelled", "failed": "Failed", jobDeferred: "Waiting; the publisher’s server failed recently",
	"verified": "verified", "missing": "missing", "mismatch": "damaged", "unreadable": "unreadable", "Not checked": "not verified yet", "Recovery pending": "being finished or checked again",
	deletionStopped: "The deletion stopped before the end. Look at the podcast.", deletionContinues: "Confirmed; the deletion continues step by step.",
	"uncertain": "not certain right now", "opening": "a notification is waiting", "escalation": "a notification is waiting", "recovery": "a notification is waiting",
	"repair_preview": "a repair waits for your approval", "repair_approved": "a repair is running", "repair_exchanged": "a repair is being finished", "repair_cancel_cleanup": "a cancelled repair is being cleaned up", "repair_abandon_cleanup": "a repair is being cleaned up", "published_cleanup": "being finished",
	"episode": "Episode audio", "identity": "Feed entry", "path": "File or folder", "declaration": "Extra",
	"file-missing": "The file is missing", "file-mismatch": "The file is damaged", "file-unreadable": "The file can’t be read", "file-unstable": "The file changed while PodCairn read it", "file-ambiguous": "The file is unclear", "file-unsupported": "The file could not be checked",
	"extra-pending": "Not downloaded yet", "extra-unavailable": "The publisher’s server does not deliver it",
	"acquired_final": "after the download", "approved_replacement": "when you approved a replacement",
}

// words shows a recorded state in plain language, and any other value as is.
func words(state string) string {
	if text, ok := plainWords[state]; ok {
		return text
	}
	return state
}

// jobWords shows the state of a started action. A single-file check ends with
// what it found.
func jobWords(state string) string {
	switch state {
	case "verified":
		return "Finished, the file is intact"
	case "missing":
		return "Finished, the file is missing"
	case "mismatch":
		return "Finished, the file is damaged"
	case "unreadable":
		return "Finished, the file can’t be read"
	}
	return words(state)
}

// failureText turns the recorded reason of an unfinished download into the
// second half of a sentence.
func failureText(code string) string {
	switch code {
	case "identity-evidence-capacity":
		return "the feed names more addresses for its episodes than PodCairn can record"
	case "folder-name-unavailable":
		return "the name for the podcast’s folder is taken or can’t be used"
	case "upstream-retry-deferred":
		return "the publisher’s server failed recently, so PodCairn waits before the next try"
	case "catalogue-recovery-required":
		return "it is not certain that the last change was saved; PodCairn has to be restarted"
	case "http-status":
		return "the publisher’s server refused the request"
	case "cancelled":
		return "it was stopped"
	case "deadline":
		return "it took too long"
	case "outbound-policy":
		return "PodCairn may not use this address"
	case "network-or-upstream":
		return "the publisher’s server could not be reached"
	case "length-mismatch":
		return "the file is not as long as the server said"
	case "incomplete-response":
		return "the connection ended too early"
	case "object-capacity-limit", "size-limit":
		return "the file is larger than the settings allow"
	case "feed-capacity-limit":
		return "the feed is larger than the settings allow"
	case "unreadable-document":
		return "the address did not return a podcast feed that can be read"
	case "unsupported-content-encoding", "unsupported-content-type", "unexpected-content-range":
		return "the publisher’s server sent something that is not complete audio"
	case "unrecognized-audio-format":
		return "PodCairn does not know the audio format of the file"
	case "unqualified-media-metadata":
		return "a detail inside the file could not be accepted"
	case "unqualified-embedded-artwork":
		return "the picture inside the file could not be accepted"
	case "unqualified-media-codec":
		return "PodCairn could not confirm how the audio in the file is encoded"
	case "unqualified-media-disclosure":
		return "PodCairn could not confirm that the file’s details contain nothing private"
	case "media-inspection-limit":
		return "the file is too large or too complex to check within the limits"
	case "unqualified-media", "media-or-name-unqualified":
		return "PodCairn could not confirm that the file is complete, playable audio"
	case "unqualified-artwork":
		return "the picture could not be accepted"
	case "name-occupied", "physical-name-alias":
		return "another file already has the name this one needs"
	case "unsafe-path":
		return "a folder has the wrong owner or permissions, is a volume of its own, or changed meanwhile"
	case "resource-budget":
		return "it is put off, because the disk is too full or a limit in the settings was reached"
	case "resource-budget-evidence-unavailable":
		return "PodCairn could not record how much disk space is missing"
	case "writer-busy":
		return "other work on this podcast is still running"
	case "publication-or-reconciliation-held":
		return "an unfinished step or a file that does not match has to be looked at first"
	case "catalogue-unavailable":
		return "PodCairn’s database could not be read"
	case "stale-generation":
		return "the settings of the podcast changed meanwhile"
	}
	return "something unexpected happened; the log may name the reason"
}

// roleWords tells where an extra was named.
func roleWords(role string) string {
	switch role {
	case "external":
		return "A file of its own"
	case "inline":
		return "Written in the feed"
	case "description", "summary", "encoded":
		return "Text in the feed"
	case "metadata":
		return "Details in the feed"
	}
	return "Named in the feed"
}

// repairWords describes the result, source and kind of a repair.
func repairWords(code string) string {
	switch code {
	case "healthy":
		return "The stored file is intact"
	case "held":
		return "Something has to be looked at first"
	case "missing":
		return "The file is missing"
	case "mismatch":
		return "The file is damaged"
	case "unreadable":
		return "The file can’t be read"
	case "backup-unavailable":
		return "Your full backup can’t be read, or does not contain this file"
	case "backup-mismatch":
		return "The file in your backup is not the archived one"
	case "exact-backup-available":
		return "Your backup has exactly this file"
	case "upstream-unavailable":
		return "The publisher does not offer a file that can be used"
	case "upstream-candidate-eligible":
		return "The publisher’s file can be used"
	case "awaiting-confirmation":
		return "Waits for your approval"
	case "restored":
		return "The file is back"
	case "replaced":
		return "The file was replaced"
	case "cancelled":
		return "Nothing was changed"
	case "backup":
		return "From your backup"
	case "upstream":
		return "From the publisher"
	case "missing-exact", "damaged-exact":
		return "the same file as before"
	case "missing-replacement", "damaged-replacement":
		return "a file that differs from the archived one"
	case repairDefective:
		return "a healthy version of a damaged file"
	}
	return words(code)
}
