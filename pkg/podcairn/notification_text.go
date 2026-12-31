package podcairn

import (
	"strings"
	"time"
)

// A receiver shows a title and a text. Both are written for a person who reads
// them on a phone without the page at hand: what happened, whether PodCairn
// goes on by itself, and where to look. The title stays plain ASCII because
// ntfy takes it from a header.
type notificationWords struct {
	kind      string // the word a webhook receives
	title     string
	one, many string // what happened; many also needs a number
	advice    string
	solved    string
}

// Only these fixed sentences may reach a receiver. The optional podcast title
// is the sole publisher-derived part.
var notificationTexts = map[string]notificationWords{
	"test":     {kind: "test", title: "Test", one: "This is a test.", advice: "Notifications from PodCairn arrive here."},
	"feed":     {kind: "feed", title: "A feed cannot be reached", one: "The feed can’t be reached.", advice: "New episodes are not found until it works again. Look at Problems.", solved: "The feed can be reached again."},
	"identity": {kind: "feed-mismatch", title: "A feed no longer matches the archive", one: "The publisher changed how episodes are identified, or the feed moved.", advice: "Nothing was replaced. Look at Problems.", solved: "The feed matches the archive again."},
	"media": {kind: "episodes", title: "Episodes could not be archived", one: "An episode could not be archived.", many: "episodes could not be archived.",
		advice: "PodCairn keeps trying where that can help. Look at Problems.", solved: "The episodes are no longer a problem."},
	"cover": {kind: "cover", title: "A cover could not be archived", one: "The cover could not be archived.", advice: "The episodes are not affected. Look at Problems.", solved: "The cover is no longer a problem."},
	"companion": {kind: "extras", title: "Extras could not be archived", one: "An extra could not be archived.", many: "extras could not be archived.",
		advice: "Extras are chapters, transcripts, pictures and show notes. Look at Problems.", solved: "The extras are no longer a problem."},
	"repair": {kind: "repair", title: "A repair needs a look", one: "A repair does not go on without you.", many: "repairs do not go on without you.",
		advice: "Look at Problems.", solved: "No repair waits for you any more."},
	"integrity": {kind: "files", title: "Archived files are damaged or missing", one: "An archived file is damaged or missing.", many: "archived files are damaged or missing.",
		advice: "PodCairn never replaces a file on its own. Look at Problems.", solved: "The archived files are fine again."},
	"storage":      {kind: "storage", title: "Disk space or a folder needs a look", one: "Disk space is short, or a folder can’t be used.", advice: "Downloads may be on hold. Look at Storage.", solved: "Disk space and folders are fine again."},
	"scheduler":    {kind: "regular-work", title: "Regular work was interrupted", one: "Regular work was interrupted.", advice: "Feeds and downloads may be late. Look at Activity and the log.", solved: "Regular work goes on again."},
	"verification": {kind: "verification", title: "The scheduled verification is incomplete", one: "The scheduled verification could not check every file.", advice: "Look at Activity and the log.", solved: "The scheduled verification works again."},
	"snapshot":     {kind: "backup", title: "The scheduled backup failed", one: "The scheduled backup failed.", advice: "Look at Backups in the settings.", solved: "The scheduled backup works again."},
	decisionRule:   {kind: "decision", title: "Something waits for your decision", one: "Something waits for your decision."},
	quietRule:      {kind: "quiet", title: "A podcast has gone quiet", one: "There was no new episode for much longer than usual.", advice: "The feed itself still loads."},
	summaryRule:    {kind: "summary", title: "Daily summary"},
}

// Stage and urgency of an event, in the words a webhook receives.
var notificationStages = map[string]string{"opening": "new", "escalation": "worse", "recovery": "solved", "test": "test"}
var notificationUrgencies = map[string]string{"info": "low", "warning": "normal", "critical": "high"}

// decisionParts tells what waits for a decision, for one podcast.
func decisionParts(newAudio, logins int64) (parts []string) {
	if newAudio > 0 {
		parts = append(parts, "new audio from the publisher for "+counted(int(newAudio), "episode", "episodes"))
	}
	if logins > 0 {
		parts = append(parts, counted(int(logins), "restored login waits", "restored logins wait")+" for your approval")
	}
	return parts
}

func capitalized(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// words returns the title and the text of a normalized event.
func (v notificationEvent) words() (title, text string) {
	w := notificationTexts[v.Category]
	title, text = w.title, w.one
	if v.Count > 1 && w.many != "" {
		text = counted(int(v.Count), "", w.many)
	}
	advice := w.advice
	switch {
	case v.Transition == "recovery":
		title, text, advice = "Solved", w.solved, "Nothing to do."
	case v.Category == decisionRule:
		if parts := decisionParts(v.NewAudio, v.Logins); len(parts) > 0 {
			text = capitalized(strings.Join(parts, ", and ")) + "."
		}
		switch {
		case v.NewAudio > 0 && v.Logins == 0:
			title, advice = "New audio from the publisher", "Nothing changes until you decide."
		case v.Logins > 0 && v.NewAudio == 0:
			title, advice = "Restored logins wait for your approval", "They don’t work until you approve them."
		default:
			advice = "Nothing changes until you decide."
		}
	case v.Category == summaryRule:
		return title, v.summary()
	}
	if v.Transition == "escalation" {
		text = "It got worse. " + text
	}
	if v.PodcastTitle != "" {
		text = v.PodcastTitle + ": " + text
	}
	return title, strings.TrimSpace(text + " " + advice)
}

// summary has one line for every podcast with something to tell.
func (v notificationEvent) summary() string {
	var lines []string
	for _, p := range v.Podcasts {
		lines = append(lines, p.line())
	}
	if more := v.PodcastCount - int64(len(v.Podcasts)); more > 0 {
		lines = append(lines, "and "+counted(int(more), "more podcast", "more podcasts"))
	}
	if len(lines) == 0 {
		lines = append(lines, "Something waits for you.")
	}
	return strings.Join(append(lines, "Nothing changes until you decide."), "\n")
}

// notificationPayload is what a generic webhook receives.
type notificationPayload struct {
	Version      int            `json:"version"`
	ID           string         `json:"id"` // the same for every attempt to deliver it
	Kind         string         `json:"kind"`
	Stage        string         `json:"stage"`
	Urgency      string         `json:"urgency"`
	Title        string         `json:"title"`
	Text         string         `json:"text"`
	Count        int64          `json:"count"`
	OccurredAt   time.Time      `json:"occurred_at"`
	Podcast      string         `json:"podcast,omitempty"`
	PodcastCount int64          `json:"podcast_count,omitempty"`
	Podcasts     []noticeDetail `json:"podcasts,omitempty"`
}

func (v notificationEvent) payload() notificationPayload {
	title, text := v.words()
	return notificationPayload{Version: 2, ID: v.ID, Kind: notificationTexts[v.Category].kind, Stage: notificationStages[v.Transition], Urgency: notificationUrgencies[v.Severity],
		Title: title, Text: text, Count: v.Count, OccurredAt: v.OccurredAt, Podcast: v.PodcastTitle, PodcastCount: v.PodcastCount, Podcasts: v.Podcasts}
}

// notificationResultWords says how a delivery ended.
func notificationResultWords(code string) string {
	switch code {
	case "pending":
		return "on its way"
	case "accepted":
		return "accepted"
	case "interrupted":
		return "PodCairn stopped before the receiver answered"
	case "superseded":
		return "not sent, because the settings changed"
	case "destination-denied":
		return "PodCairn may not use this address; an address on your own network needs a network rule"
	case "tls-rejected":
		return "the receiver’s certificate was not accepted"
	case "authentication-rejected":
		return "the receiver refused the token"
	case "timeout":
		return "the receiver did not answer in time"
	case "connection-failed":
		return "the receiver can’t be reached"
	case "rate-limited":
		return "the receiver asks for fewer messages"
	case "redirect-rejected":
		return "the receiver answered with a redirect, which PodCairn does not follow"
	case "receiver-failed":
		return "the receiver reports a fault of its own"
	case "request-rejected":
		return "the receiver refused the message"
	case "response-incomplete":
		return "the receiver’s answer was not complete"
	case "cancelled":
		return "cancelled"
	case "invalid-configuration":
		return "the saved address or token can’t be used"
	case "invalid-event":
		return "the message could not be written"
	}
	return code
}
