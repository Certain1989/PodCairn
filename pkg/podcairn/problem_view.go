package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	Pause        bool // offer to pause the podcast

	// What the operator can acknowledge here, or has acknowledged at At.
	Kind, Cause, Seen string
	Missing           string // the recordings among them that can be asked for again
	Known             bool
	Shown             string // the acknowledged ones that Undo is about
	At                template.HTML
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
	open := p.Integrity.open()
	a, page := &open, "/podcasts/"+p.Meta.Slug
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
			for _, issue := range p.Issues {
				if issue.Link == s.Link {
					s.Next = nextOf(s.Next, n, issue.Count)
				}
			}
			s.Text = counted(n, one, many)
			out = append(out, s)
		}
	}
	if p.BrokenID != "" {
		text := "“" + p.BrokenTitle + "” is damaged."
		detail, cause := "The file on disk no longer matches what was archived.", "mismatch"
		switch {
		case a.Missing > 0:
			cause = "missing"
			text, detail = "The file of “"+p.BrokenTitle+"” is missing.", "It was archived, but it is no longer in the podcast’s folder."
		case a.Unreadable > 0:
			cause = "unreadable"
			text, detail = "The file of “"+p.BrokenTitle+"” can’t be read.", "The disk or its permissions refused the last verification. PodCairn tries again after an hour, once no download and no regular verification is waiting, unless scheduled verification is off."
		}
		out = append(out, problemSentence{Owner: true, Text: text, Detail: detail + " PodCairn never replaces a file on its own.", Link: page + "/repair/" + p.BrokenID, Next: "Repair…", Verify: true, Kind: problemFile, Cause: cause})
	} else {
		add(a.Damaged, problemSentence{Owner: true, Detail: "The files on disk no longer match what was archived. PodCairn never replaces a file on its own.", Link: link("damaged"), Kind: problemFile, Cause: "mismatch", Next: "Show episodes", Verify: true}, "episode is damaged.", "episodes are damaged.")
		add(a.Missing, problemSentence{Owner: true, Detail: "They were archived, but are no longer in the podcast’s folder. PodCairn never replaces a file on its own.", Link: link("missing"), Kind: problemFile, Cause: "missing", Next: "Show episodes", Verify: true}, "episode file is missing.", "episode files are missing.")
		add(a.Unreadable, problemSentence{Owner: true, Detail: "The disk or its permissions refused the last verification. PodCairn tries again after an hour, once no download and no regular verification is waiting, unless scheduled verification is off.", Link: link("unreadable"), Kind: problemFile, Cause: "unreadable", Next: "Show episodes", Verify: true}, "episode file can’t be read.", "episode files can’t be read.")
	}
	add(a.Ambiguous, problemSentence{Owner: true, Detail: "Something else changed or replaced the file while PodCairn looked at it, so its state is open.", Link: link("ambiguous"), Kind: problemFile, Cause: "ambiguous", Next: "Show episodes", Verify: true}, "episode file is unclear.", "episode files are unclear.")
	if a.coverFault() {
		out = append(out, problemSentence{Owner: true, Text: "The cover image is damaged or missing.", Detail: "The episodes are not affected.", Link: page, Next: "Open podcast", Verify: true, Kind: problemCoverFile})
	}
	add(a.CompanionDamaged, problemSentence{Owner: true, Detail: "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately.", Link: link("companion-damaged"), Kind: problemExtraFile, Next: "Show extras", Verify: true}, "extra file is damaged or missing.", "extra files are damaged or missing.")
	add(a.ChangedAudio, problemSentence{Owner: true, Detail: "Your archived originals are safe and nothing was downloaded. You can keep the new versions as well.", Link: page + "#choices", Next: "Decide"}, "episode has new audio from the publisher.", "episodes have new audio from the publisher.")
	add(a.Choices-a.ChangedAudio, problemSentence{Owner: true, Detail: "They came back with a restored backup and don’t work until you approve them.", Link: page + "/distribution", Next: "Review logins"}, "RSS login waits for your approval.", "RSS logins wait for your approval.")
	add(a.Held, problemSentence{Owner: true, Detail: "PodCairn could not establish that archiving them is safe, so it did not go ahead.", Link: link("held"), Kind: problemHeld, Next: "See why"}, "episode is held back.", "episodes are held back.")
	if a.DamagedEntries > 0 {
		out = append(out, problemSentence{Text: "The feed contains damaged entries.", Detail: "They were left out; all other episodes are archived as usual. Only the publisher can repair them. PodCairn tries again at every check and does not mark missing episodes as withdrawn meanwhile.", Link: link("conflict"), Next: "Show details"})
	}
	add(a.Conflicts-a.DamagedEntries, problemSentence{Owner: true, Detail: "The feed describes episodes in a way that fits more than one recording. Nothing was replaced.", Link: link("conflict"), Kind: problemIdentity, Next: "Show details"}, "episode identity is unclear.", "episode identities are unclear.")
	add(a.UnknownPaths, problemSentence{Owner: true, Detail: "They are in the podcast’s folder but were not put there by PodCairn. It leaves them alone.", Link: link("unknown"), Kind: problemUnknown, Next: "Show details"}, "file is unknown.", "files are unknown.")
	add(a.IntentHeld+a.Preview, problemSentence{Owner: true, Detail: "An interrupted or prepared repair needs a look before it goes on.", Link: link("recovery"), Kind: problemRepair, Next: "Show details"}, "repair waits for you.", "repairs wait for you.")

	feedAnswer := commonAnswer(openProblems(p.items, problemFeed, ""), "the feed")
	if p.Integrity.Known.Feed > 0 {
		// Listed below, among what was acknowledged.
	} else if p.AccessEnded && !p.Meta.Paused && !p.Meta.Retired {
		out = append(out, problemSentence{Owner: true, Text: "Access may have ended.", Since: recordedTime(p.AccessRefusedSince, ""), Detail: feedAnswer + " PodCairn asks only once a day now and deletes nothing: archived episodes and your private RSS stay. Pause the podcast, or enter its new address or login.", Link: page + "#feed-address", Next: "Change address", Feed: true, Pause: true, Kind: problemFeed})
	} else if p.FeedProblem != "" {
		out = append(out, problemSentence{Owner: true, Kind: problemFeed, Text: "The feed can’t be read.", Detail: p.FeedProblem + " Archived episodes are not affected.", Link: page + "#feed-address", Next: "Open podcast", Feed: true})
	} else if feed := p.incident("feed"); feed != nil {
		out = append(out, problemSentence{Owner: true, Text: "The feed can’t be reached.", Since: recordedTime(feed.First, ""), Kind: problemFeed, Detail: strings.TrimSpace(feedAnswer + " PodCairn keeps trying. Archived episodes are not affected. If the podcast has moved, enter its new address."), Link: page + "#feed-address", Next: "Change address", Feed: true})
	} else if p.Failed || p.FeedRetry {
		out = append(out, problemSentence{Text: "The last look at the feed failed.", Detail: "PodCairn tries again by itself.", Feed: true})
	}
	// Incidents whose evidence is not already one of the sentences above.
	explained := map[string]bool{
		"feed": true, decisionRule: true,
		"integrity": a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.CompanionDamaged > 0 || a.coverFault(),
		"media":     a.Held > 0 && !p.failing(problemEpisode), "identity": (a.Conflicts > a.DamagedEntries || a.Held > 0) && !p.failing(problemPublisher),
		"repair": a.IntentHeld+a.Preview > 0,
	}
	for _, v := range p.NotificationIncidents {
		if !explained[v.Rule] {
			out = append(out, p.describeIncident(v, page))
		}
	}

	add(a.Unchecked, problemSentence{Detail: "The next verification takes care of it.", Verify: true}, "episode is waiting to be verified for the first time.", "episodes are waiting to be verified for the first time.")
	add(a.Stale, problemSentence{Detail: fmt.Sprintf("Their last verification is more than %d days old. The next one takes care of it.", a.FreshDays()), Verify: true}, "episode is due for verification.", "episodes are due for verification.")
	if a.Unchecked+a.Stale == 0 {
		add(a.CompanionUnchecked+a.CompanionStale, problemSentence{Detail: "The next verification takes care of it.", Link: link("companion-unchecked"), Verify: true}, "extra is waiting to be verified.", "extras are waiting to be verified.")
	}
	// Those that fail for long have a sentence of their own already.
	failing := 0
	if p.incident("companion") != nil {
		failing = len(openProblems(p.items, problemExtra, ""))
	}
	add(a.CompanionIncomplete-a.CompanionDamaged-a.CompanionGone-failing, problemSentence{Detail: "Extras are chapters, transcripts, pictures and show notes. The audio is judged separately, and PodCairn asks for them again later.", Link: link("incomplete"), Next: "Show extras"}, "extra could not be archived yet.", "extras could not be archived yet.")
	add(a.RepairPending+a.CleanupPending, problemSentence{Detail: "PodCairn finishes it by itself.", Link: link("recovery"), Next: "Show details"}, "repair is being finished.", "repairs are being finished.")
	add(a.Protected, problemSentence{Detail: "The original files are kept, but left out of your private RSS because they did not pass every check and have no repaired copy.", Link: link("protected"), Next: "Show details"}, "episode is kept but not published.", "episodes are kept but not published.")
	if p.OtherRetry {
		out = append(out, problemSentence{Text: "A download from another server failed.", Detail: "PodCairn tries again by itself."})
	}
	if p.Integrity.Known.Total > p.Integrity.Known.Gone && p.items == nil {
		out = append(out, problemSentence{Known: true, Text: "Acknowledged problems."}) // read without names
	}
	out = append(out, p.describeKnown()...)
	p.describeNotOffered(a.CompanionGone, link("incomplete"))
	if len(out) == 0 && len(p.NotOffered) == 0 {
		out = append(out, problemSentence{Owner: true, Text: "The recorded state of this podcast needs a look.", Detail: "Some of its stored details could not be confirmed.", Link: page, Next: "Open podcast", Verify: true})
	}
	slices.SortStableFunc(out, func(x, y problemSentence) int { return x.rank() - y.rank() })
	for i, s := range out {
		if s.Owner && s.Kind != "" {
			out[i].Seen = problemsSeen(openProblems(p.items, s.Kind, s.Cause))
			if s.Kind == problemEpisode {
				out[i].Missing = problemsSeen(openProblems(p.items, s.Kind, causeGone))
			}
		}
	}
	p.Sentences, p.NeedsOwner = out, len(out) > 0 && out[0].Owner
}

const (
	rankOwner = iota
	rankByItself
	rankKnown
)

func (s problemSentence) rank() int {
	switch {
	case s.Owner:
		return rankOwner
	case s.Known:
		return rankKnown
	}
	return rankByItself
}

// describeNotOffered lists what the publisher doesn't have. It is kept apart
// from the problems, because nothing is wrong here and nobody has to act.
func (p *problemArchive) describeNotOffered(extras int, link string) {
	p.NotOffered = nil
	answer := func(kind, it, otherwise string) string {
		var items []problemItem
		for _, i := range p.items {
			if i.Kind == kind && i.notOffered() {
				items = append(items, i)
			}
		}
		if text := commonAnswer(items, it); text != "" {
			return text
		}
		return otherwise
	}
	if n := p.Integrity.Known.Gone; n > 0 {
		s := problemSentence{Text: counted(n, "recording is not available.", "recordings are not available."), Next: "Show episodes", Kind: problemEpisode, Cause: causeGone, Shown: acknowledgedSeen(acknowledgedHere(p.items, problemEpisode, causeGone))}
		s.Link = explorerFilters{Archive: p.Meta.Slug, Integrity: "Pending", Sort: "date"}.link()
		s.Detail = answer(problemEpisode, "them", "The publisher’s server says that they don’t exist.")
		if n == 1 {
			s.Detail = answer(problemEpisode, "it", "The publisher’s server says that it doesn’t exist.")
			for _, i := range p.items {
				if i.Kind == problemEpisode && i.notOffered() {
					s.Link, s.Next = "/podcasts/"+p.Meta.Slug+"/episode/"+i.Episode, "Open episode"
					if title := p.titles[i.Episode]; title != "" {
						s.Text = "“" + title + "” is not available."
					}
				}
			}
		}
		p.NotOffered = append(p.NotOffered, s)
	}
	if p.CoverGone > 0 {
		p.NotOffered = append(p.NotOffered, problemSentence{Text: "The cover is not available.", Detail: answer(problemCover, "it", "The publisher’s server says that it doesn’t exist.")})
	}
	if extras > 0 {
		it, otherwise := "them", "The publisher’s server says that they don’t exist."
		if extras == 1 {
			it, otherwise = "it", "The publisher’s server says that it doesn’t exist."
		}
		s := problemSentence{Text: counted(extras, "extra is not available.", "extras are not available."), Detail: answer(problemExtra, it, otherwise), Link: link, Next: "Show extras"}
		p.NotOffered = append(p.NotOffered, s)
	}
}

// nextOf names a link to a list. A list can hold more than its sentence counts,
// such as what was acknowledged, and then it says how much.
func nextOf(next string, n, listed int) string {
	if next == "" || listed <= n {
		return next
	}
	return fmt.Sprintf("Show all %d", listed)
}

// failing reports an open problem of a kind that has no count of its own.
func (p *problemArchive) failing(kind string) bool {
	return len(openProblems(p.items, kind, "")) > 0
}

// incidentKinds are the single problems behind an incident that no other
// sentence explains.
var incidentKinds = map[string]string{"media": problemEpisode, "identity": problemPublisher, "cover": problemCover, "companion": problemExtra}

func (p *problemArchive) describeIncident(v notificationIncidentView, page string) problemSentence {
	s := problemSentence{Owner: true, Text: v.Label + ".", Since: recordedTime(v.First, ""), Detail: incidentAdvice[v.Rule], Link: page, Next: "Open podcast", Kind: incidentKinds[v.Rule]}
	items := openProblems(p.items, s.Kind, "")
	if len(items) == 0 {
		return s
	}
	many := len(items) > 1
	it := map[bool]string{false: "it", true: "them"}[many]
	switch s.Kind {
	case problemEpisode:
		s.Text = counted(len(items), "episode can’t be downloaded.", "episodes can’t be downloaded.")
		s.Link, s.Next = explorerFilters{Archive: p.Meta.Slug, Integrity: "Pending", Sort: "date"}.link(), nextOf("Show episodes", len(items), p.count("pending"))
		if !many {
			s.Link, s.Next = page+"/episode/"+items[0].Episode, "Open episode"
			if title := p.titles[items[0].Episode]; title != "" {
				s.Text = "“" + title + "” can’t be downloaded."
			}
		}
	case problemExtra:
		s.Text = counted(len(items), "extra can’t be downloaded.", "extras can’t be downloaded.")
		s.Link, s.Next = problemDetailLink(p.Meta.Slug, "incomplete", 0), nextOf("Show extras", len(items), p.count("incomplete"))
	case problemCover:
		s.Text = "The cover can’t be downloaded."
	default:
		return s
	}
	answer := commonAnswer(items, it)
	if answer == "" && len(items) > 1 {
		answer = "The reasons differ; each one is shown with its episode."
	}
	s.Detail = strings.TrimSpace(answer + " " + s.Detail)
	return s
}

// incidentLabels name the lasting problems on pages; receivers get the
// notificationTexts.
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
	"verification": "The scheduled verification is incomplete",
	"snapshot":     "The scheduled backup failed",
	decisionRule:   "Something waits for your decision",
	quietRule:      "A podcast has gone quiet",
	summaryRule:    "Daily summary",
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

// NeedsYou, ByItself, Acknowledged and NotOffered are the sections of the page.
// A podcast with problems of more than one sort is listed in each of them, and
// only the first time with its anchor.
func (v problemOverview) NeedsYou() []problemArchive     { return v.section(rankOwner) }
func (v problemOverview) ByItself() []problemArchive     { return v.section(rankByItself) }
func (v problemOverview) Acknowledged() []problemArchive { return v.section(rankKnown) }
func (v problemOverview) section(rank int) (out []problemArchive) {
	for _, p := range slices.Concat(v.Owner, v.Waiting) {
		sentences := p.Sentences // sorted by rank
		p.Sentences = nil
		for _, s := range sentences {
			if s.rank() == rank {
				p.Sentences = append(p.Sentences, s)
			}
		}
		if len(p.Sentences) > 0 {
			p.Repeated = sentences[0].rank() < rank
			out = append(out, p)
		}
	}
	return out
}
func (v problemOverview) NotOffered() (out []problemArchive) {
	for _, p := range slices.Concat(v.Owner, v.Waiting) {
		if len(p.NotOffered) > 0 {
			p.Repeated = len(p.Sentences) > 0
			out = append(out, p)
		}
	}
	return out
}
