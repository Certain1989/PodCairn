package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"html/template"
	"slices"
	"strings"
)

// problemSentence is one thing recorded about a podcast, in plain words.
// Owner separates what waits for a decision from what PodCairn repeats.
type problemSentence struct {
	Owner        bool
	Text, Detail string
	Since        template.HTML
	Link, Next   string
	Verify, Feed bool // offer to verify the podcast or to read its feed again
}

// The waiting group follows the group that needs the owner. Its cursor has a
// prefix, so that one parameter continues either group.
const (
	problemWaitingPrefix = "w-"
	problemWaitingStart  = "00000000000000000000000000000000"
)

func parseProblemAfter(after string) (waiting bool, id string, valid bool) {
	id, waiting = strings.CutPrefix(after, problemWaitingPrefix)
	return waiting, id, after == "" || validRootBinding(id)
}

// problemPager keeps one page of rows, those that need the owner first,
// while every podcast is read once in the order of its identifier.
type problemPager struct {
	waiting        bool
	after          string
	owner, waiters []problemArchive
}

func (p *problemPager) add(row problemArchive) {
	if row.NeedsOwner {
		if !p.waiting && row.id > p.after && len(p.owner) <= problemPageSize {
			p.owner = append(p.owner, row)
		}
		return
	}
	if (!p.waiting || row.id > p.after) && len(p.waiters) <= problemPageSize {
		p.waiters = append(p.waiters, row)
	}
}

// page returns the rows of both groups and the cursor of the next page.
func (p *problemPager) page() (owner, waiters []problemArchive, next string) {
	if len(p.owner) > problemPageSize {
		owner = p.owner[:problemPageSize]
		return owner, nil, owner[len(owner)-1].id
	}
	room := problemPageSize - len(p.owner)
	if len(p.waiters) <= room {
		return p.owner, p.waiters, ""
	}
	waiters = p.waiters[:room]
	last := problemWaitingStart
	if room > 0 {
		last = waiters[room-1].id
	}
	return p.owner, waiters, problemWaitingPrefix + last
}

// readBrokenEpisode names the episode when exactly one archived file is
// missing, damaged or unreadable, so that its repair is one step away.
func readBrokenEpisode(ctx context.Context, q *sql.Conn, m *PodcastMeta, podcast string) (id, title string, e error) {
	e = q.QueryRowContext(ctx, `SELECT e.episode_id,`+publisherDisplayTitleSQL+` FROM episodes e INDEXED BY notification_audio_damage WHERE e.podcast_id=? AND e.phase='archived' AND e.verification_status IN ('missing','mismatch','unreadable') LIMIT 1`, podcast).Scan(&id, &title)
	if errors.Is(e, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, episodeLabel(m, &EpisodeEntry{Title: title}), e
}

func (p *problemArchive) incident(rule string) *notificationIncidentView {
	i := slices.IndexFunc(p.NotificationIncidents, func(v notificationIncidentView) bool { return v.Rule == rule })
	if i < 0 {
		return nil
	}
	return &p.NotificationIncidents[i]
}

// describe turns the recorded counts into sentences, those that need the
// owner first. The counts themselves stay in Issues.
func (p *problemArchive) describe() {
	a, page := &p.Integrity, "/podcasts/"+p.Meta.Slug
	var out []problemSentence
	link := func(key string) string {
		for _, issue := range p.Issues {
			if issue.Key == key {
				return issue.Link
			}
		}
		return page
	}
	add := func(n int, s problemSentence, one, many string) {
		if n > 0 {
			s.Text = counted(n, one, many)
			out = append(out, s)
		}
	}
	if p.BrokenID != "" {
		text := "“" + p.BrokenTitle + "” is damaged."
		detail := "The file on disk no longer matches what was archived."
		switch {
		case a.Missing > 0:
			text, detail = "The file of “"+p.BrokenTitle+"” is missing.", "It was archived, but it is no longer in the podcast’s folder."
		case a.Unreadable > 0:
			text, detail = "The file of “"+p.BrokenTitle+"” can’t be read.", "The disk or its permissions refused the last verification."
		}
		out = append(out, problemSentence{Owner: true, Text: text, Detail: detail + " PodCairn never replaces a file on its own.", Link: page + "/repair/" + p.BrokenID, Next: "Repair…", Verify: true})
	} else {
		add(a.Damaged, problemSentence{Owner: true, Detail: "The files on disk no longer match what was archived. PodCairn never replaces a file on its own.", Link: link("damaged"), Next: "Show episodes", Verify: true}, "episode is damaged.", "episodes are damaged.")
		add(a.Missing, problemSentence{Owner: true, Detail: "They were archived, but are no longer in the podcast’s folder. PodCairn never replaces a file on its own.", Link: link("missing"), Next: "Show episodes", Verify: true}, "episode file is missing.", "episode files are missing.")
		add(a.Unreadable, problemSentence{Owner: true, Detail: "The disk or its permissions refused the last verification.", Link: link("unreadable"), Next: "Show episodes", Verify: true}, "episode file can’t be read.", "episode files can’t be read.")
	}
	add(a.Ambiguous, problemSentence{Owner: true, Detail: "Something else changed or replaced the file while PodCairn looked at it, so its state is open.", Link: link("ambiguous"), Next: "Show episodes", Verify: true}, "episode file is unclear.", "episode files are unclear.")
	if a.coverFault() {
		out = append(out, problemSentence{Owner: true, Text: "The cover image is damaged or missing.", Detail: "The episodes are not affected.", Link: page, Next: "Open podcast", Verify: true})
	}
	add(a.CompanionDamaged, problemSentence{Owner: true, Detail: "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately.", Link: link("companion-damaged"), Next: "Show extras", Verify: true}, "extra file is damaged or missing.", "extra files are damaged or missing.")
	add(a.ChangedAudio, problemSentence{Owner: true, Detail: "Your archived originals are safe and nothing was downloaded. You can keep the new versions as well.", Link: page + "#choices", Next: "Decide"}, "episode has new audio from the publisher.", "episodes have new audio from the publisher.")
	add(a.Choices-a.ChangedAudio, problemSentence{Owner: true, Detail: "They came back with a restored backup and don’t work until you approve them.", Link: page + "/distribution", Next: "Review logins"}, "RSS login waits for your approval.", "RSS logins wait for your approval.")
	add(a.Held, problemSentence{Owner: true, Detail: "PodCairn could not establish that archiving them is safe, so it did not go ahead.", Link: link("held"), Next: "See why"}, "episode is held back.", "episodes are held back.")
	if a.DamagedEntries > 0 {
		out = append(out, problemSentence{Text: "The feed contains damaged entries.", Detail: "They were left out; all other episodes are archived as usual. Only the publisher can repair them. PodCairn tries again at every check and does not mark missing episodes as withdrawn meanwhile.", Link: link("conflict"), Next: "Show details"})
	}
	add(a.Conflicts-a.DamagedEntries, problemSentence{Owner: true, Detail: "The feed describes episodes in a way that fits more than one recording. Nothing was replaced.", Link: link("conflict"), Next: "Show details"}, "episode identity is unclear.", "episode identities are unclear.")
	add(a.UnknownPaths, problemSentence{Owner: true, Detail: "They are in the podcast’s folder but were not put there by PodCairn. It leaves them alone.", Link: link("unknown"), Next: "Show details"}, "file is unknown.", "files are unknown.")
	add(a.IntentHeld+a.Preview, problemSentence{Owner: true, Detail: "An interrupted or prepared repair needs a look before it goes on.", Link: link("recovery"), Next: "Show details"}, "repair waits for you.", "repairs wait for you.")

	if p.FeedProblem != "" {
		out = append(out, problemSentence{Owner: true, Text: "The feed can’t be read.", Detail: p.FeedProblem + " Archived episodes are not affected.", Link: page + "#feed-address", Next: "Open podcast", Feed: true})
	} else if feed := p.incident("feed"); feed != nil {
		out = append(out, problemSentence{Owner: true, Text: "The feed can’t be reached.", Since: recordedTime(feed.First, ""), Detail: "PodCairn keeps trying. Archived episodes are not affected. If the podcast has moved, enter its new address.", Link: page + "#feed-address", Next: "Change address", Feed: true})
	} else if p.Failed || p.FeedRetry {
		out = append(out, problemSentence{Text: "The last look at the feed failed.", Detail: "PodCairn tries again by itself.", Feed: true})
	}
	// Incidents whose evidence is not already one of the sentences above.
	explained := map[string]bool{
		"feed": true, decisionRule: true,
		"integrity": a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.CompanionDamaged > 0 || a.coverFault(),
		"media":     a.Held > 0, "identity": a.Conflicts > a.DamagedEntries,
		"repair": a.IntentHeld+a.Preview > 0,
	}
	for _, v := range p.NotificationIncidents {
		if !explained[v.Rule] {
			out = append(out, problemSentence{Owner: true, Text: v.Label + ".", Since: recordedTime(v.First, ""), Detail: incidentAdvice[v.Rule], Link: page, Next: "Open podcast"})
		}
	}

	add(a.Unchecked, problemSentence{Detail: "The next verification takes care of it.", Verify: true}, "episode is waiting to be verified for the first time.", "episodes are waiting to be verified for the first time.")
	add(a.Stale, problemSentence{Detail: "Their last verification is more than 7 days old. The next one takes care of it.", Verify: true}, "episode is due for verification.", "episodes are due for verification.")
	if a.Unchecked+a.Stale == 0 {
		add(a.CompanionUnchecked+a.CompanionStale, problemSentence{Detail: "The next verification takes care of it.", Link: link("companion-unchecked"), Verify: true}, "extra is waiting to be verified.", "extras are waiting to be verified.")
	}
	add(a.CompanionIncomplete-a.CompanionDamaged, problemSentence{Detail: "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately, and PodCairn asks for them again later.", Link: link("incomplete"), Next: "Show extras"}, "extra could not be archived yet.", "extras could not be archived yet.")
	add(a.RepairPending+a.CleanupPending, problemSentence{Detail: "PodCairn finishes it by itself.", Link: link("recovery"), Next: "Show details"}, "repair is being finished.", "repairs are being finished.")
	add(a.Protected, problemSentence{Detail: "The original files are kept, but left out of your private RSS because they did not pass every check and have no repaired copy.", Link: link("protected"), Next: "Show details"}, "episode is kept but not published.", "episodes are kept but not published.")
	if p.OtherRetry {
		out = append(out, problemSentence{Text: "A download from another server failed.", Detail: "PodCairn tries again by itself."})
	}
	if len(out) == 0 {
		out = append(out, problemSentence{Owner: true, Text: "The recorded state of this podcast needs a look.", Detail: "Some of its stored details could not be confirmed.", Link: page, Next: "Open podcast", Verify: true})
	}
	slices.SortStableFunc(out, func(x, y problemSentence) int {
		if x.Owner == y.Owner {
			return 0
		} else if x.Owner {
			return -1
		}
		return 1
	})
	p.Sentences, p.NeedsOwner = out, out[0].Owner
}

// incidentLabels name the lasting problems on pages; receivers get the
// fixed notificationDescriptions.
var incidentLabels = map[string]string{
	"feed":         "The feed can’t be reached",
	"identity":     "The feed no longer matches the archive",
	"media":        "An episode could not be archived",
	"cover":        "The cover could not be archived",
	"companion":    "Extras could not be archived",
	"repair":       "A repair needs a look",
	"integrity":    "Archived files are damaged or missing",
	"storage":      "Disk space or a folder needs a look",
	"scheduler":    "Regular work was interrupted",
	"verification": "The scheduled verification was interrupted",
	"snapshot":     "The scheduled backup failed",
	decisionRule:   "A choice is waiting for you",
	quietRule:      "No new episode for much longer than usual",
	summaryRule:    "Waiting choices and quiet podcasts",
}

var incidentAdvice = map[string]string{
	"media":     "PodCairn keeps trying where that can help.",
	"identity":  "The publisher changed how episodes are identified, or the feed moved. Nothing was replaced.",
	"cover":     "The episodes are not affected.",
	"companion": "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately.",
	"integrity": "Verify the podcast to see its current state.",
	"repair":    "An interrupted repair needs a look before it goes on.",
}

// Found and Clear split the categories into those with a count, offered as
// filters, and those without. Two categories only repeat the others.
func (v problemOverview) Found() (out []problemCounter) {
	for _, c := range v.Counters {
		if c.Count > 0 && c.Key != "degraded" && c.Key != "actionable" || c.Selected {
			out = append(out, c)
		}
	}
	return out
}
func (v problemOverview) Clear() (out []string) {
	for _, c := range v.Counters {
		if c.Count == 0 && c.Key != "degraded" && c.Key != "actionable" {
			out = append(out, c.Label)
		}
	}
	return out
}

// All is the unfiltered view; Continued says that this is a later page.
func (v problemOverview) All() string     { return problemLink("", "", v.Label) }
func (v problemOverview) Continued() bool { return v.continued }

// Quiet reports that nothing at all was recorded, for the whole archive.
func (v problemOverview) Quiet() bool {
	return v.Total > 0 && v.Affected == 0 && v.Issue == "" && v.Label == "" && len(v.NotificationIncidents) == 0 && !v.NotificationUnavailable &&
		!v.RestoreReview.Pending && !v.RestoreReview.Uncertain && v.UnknownStaging == 0 && !v.RootIncomplete && !v.StagingIncomplete
}
