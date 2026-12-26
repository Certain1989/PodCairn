package podcairn

import (
	"strings"
	"testing"
)

func TestNotificationWords(t *testing.T) {
	for _, tc := range []struct {
		name        string
		event       notificationEvent
		title, text string
	}{
		{"one episode", notificationEvent{Category: "media", Transition: "opening", Count: 1}, "Episodes could not be archived", "An episode could not be archived. PodCairn keeps trying where that can help. Look at Problems."},
		{"several episodes of a podcast", notificationEvent{Category: "media", Transition: "opening", Count: 3, PodcastTitle: "Example"}, "Episodes could not be archived", "Example: 3 episodes could not be archived. PodCairn keeps trying where that can help. Look at Problems."},
		{"escalation", notificationEvent{Category: "cover", Transition: "escalation", Count: 1, PodcastTitle: "Example"}, "A cover could not be archived", "Example: It got worse. The cover could not be archived. The episodes are not affected. Look at Problems."},
		{"recovery", notificationEvent{Category: "feed", Transition: "recovery", PodcastTitle: "Example"}, "Solved", "Example: The feed can be reached again. Nothing to do."},
		{"new audio", notificationEvent{Category: decisionRule, Transition: "opening", Count: 1, NewAudio: 1}, "New audio from the publisher", "New audio from the publisher for 1 episode. Nothing changes until you decide."},
		{"restored logins", notificationEvent{Category: decisionRule, Transition: "opening", Count: 2, Logins: 2}, "Restored logins wait for your approval", "2 restored logins wait for your approval. They don’t work until you approve them."},
		{"both", notificationEvent{Category: decisionRule, Transition: "opening", Count: 3, NewAudio: 2, Logins: 1}, "Something waits for your decision", "New audio from the publisher for 2 episodes, and 1 restored login waits for your approval. Nothing changes until you decide."},
		{"summary", notificationEvent{Category: summaryRule, Transition: "opening", PodcastCount: 3, Podcasts: []noticeDetail{{Title: "A", NewAudio: 1}, {Title: "B", Quiet: true}}}, "Daily summary", "A: new audio from the publisher for 1 episode\nB: no new episode for much longer than usual\nand 1 more podcast\nNothing changes until you decide."},
		{"test", notificationEvent{Category: "test", Transition: "test"}, "Test", "This is a test. Notifications from PodCairn arrive here."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if title, text := tc.event.words(); title != tc.title || text != tc.text {
				t.Errorf("%q, %q", title, text)
			}
		})
	}
}

// Every kind of problem has complete words, and a title that fits a header.
func TestNotificationTextsComplete(t *testing.T) {
	kinds := make(map[string]bool)
	for category, w := range notificationTexts {
		if w.kind == "" || kinds[w.kind] || w.title == "" || strings.ContainsFunc(w.title, func(r rune) bool { return r > 126 }) {
			t.Error(category, w)
		}
		kinds[w.kind] = true
		if incidentLabels[category] == "" && category != "test" {
			t.Error("no label on pages", category)
		}
		if _, lasting := map[string]bool{"test": true, decisionRule: true, quietRule: true, summaryRule: true}[category]; !lasting && (w.one == "" || w.advice == "" || w.solved == "") {
			t.Error("incomplete", category)
		}
	}
}

func TestFailureTextsAreClauses(t *testing.T) {
	general := failureText("unknown")
	for _, code := range []string{"cancelled", "deadline", "network-or-upstream", "resource-budget", "writer-busy", "unsafe-path", "stale-generation"} {
		if v := failureText(code); v == general || strings.HasSuffix(v, ".") || strings.Contains(v, code) {
			t.Error(code, v)
		}
	}
}
