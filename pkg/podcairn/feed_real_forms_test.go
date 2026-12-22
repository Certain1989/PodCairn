package podcairn

import (
	"html"
	"strings"
	"testing"
)

// Forms seen in a large real Podcasting 2.0 feed. None of them may make the
// whole feed unusable or its context incomplete, and none may relax the
// protection of a value that is actually private.
func TestRealFeedForms(t *testing.T) {
	const base = "https://publisher.example/show/feed.xml"
	feed := func(channel, item string) string {
		return `<rss xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Stay Tuned Show</title>` + channel +
			`<item><guid>episode-one</guid><title>One</title>` + item + `<enclosure url="https://media.example/one.mp3?source=feed" type="audio/mpeg"/></item></channel></rss>`
	}
	t.Run("long-show-notes", func(t *testing.T) {
		notes := "<p>" + strings.Repeat("Long show notes. ", 70<<10/17) + "</p>"
		if _, e := parseFeedScoped([]byte(feed("", `<content:encoded><![CDATA[`+notes+`]]></content:encoded>`)), nil, base); e != nil {
			t.Fatalf("show notes over 64 KiB refused: %v", e)
		}
		huge := strings.Repeat("x", maxXMLText+1)
		if _, e := parseFeedScoped([]byte(feed("", `<content:encoded>`+huge+`</content:encoded>`)), nil, base); e == nil {
			t.Fatal("text over the bound accepted")
		}
	})
	evidence := func(t *testing.T, notes string) *feedReferenceEvidence {
		t.Helper()
		f, e := parseFeedScoped([]byte(feed("", `<content:encoded><![CDATA[`+notes+`]]></content:encoded>`)), nil, base)
		catMust(t, e)
		return collectFeedPrivacy(f, base, base)
	}
	t.Run("malformed-note-markup", func(t *testing.T) {
		r := evidence(t, `<p><strong>Links</p></strong><a href="../private/notes?token=sample-secret-4711">x</a></br><img src='../art.png?size=big'>`)
		if r.incomplete {
			t.Fatal("malformed markup left the context incomplete")
		}
		for _, v := range []string{"https://publisher.example/private/notes?token=sample-secret-4711", "https://publisher.example/art.png?size=big"} {
			if r.refs[v] == 0 {
				t.Errorf("relative reference %q not resolved", v)
			}
		}
		if r.refs["https://publisher.example/private/notes?token=sample-secret-4711"].role() != locatorRoleLocator {
			t.Error("credential link not a locator")
		}
		for _, notes := range []string{`<p><a xml:base="../other/" href="x?a=b">x</p></a>`, `<p><base href="https://other.example/">x</a>`} {
			if !evidence(t, notes).incomplete {
				t.Errorf("unscoped base override accepted: %s", notes)
			}
		}
	})
	t.Run("publisher-typo-links", func(t *testing.T) {
		raws := []string{"hhttps://tickets.example/event/1549163", "mailto:https://video.example/@channel", "http://Some Title - With Spaces"}
		var notes strings.Builder
		for _, raw := range raws {
			notes.WriteString(`<a href="` + raw + `">x</a> `)
		}
		r := evidence(t, notes.String())
		if r.incomplete {
			t.Fatal("scheme-qualified typo links left the context incomplete")
		}
		for _, raw := range raws {
			if r.refs[raw]&feedLocator == 0 {
				t.Errorf("typo link %q not retained", raw)
			}
		}
		if !evidence(t, `<a href="../x%ZZ?a=1">x</a>`).incomplete {
			t.Error("unresolvable relative link accepted as complete")
		}
	})
	t.Run("markdown-in-link", func(t *testing.T) {
		const raw = "://[http://short.example/offer](http://short.example/offer)?utm_source=publisher.example&utm_campaign=daily%3A2026"
		r := evidence(t, `<a href="`+html.EscapeString(raw)+`">x</a>`)
		if r.incomplete {
			t.Fatal("embedded absolute addresses left the context incomplete")
		}
		if r.refs[raw]&feedLocator == 0 || r.refs["http://short.example/offer"] == 0 {
			t.Error("raw value or embedded address not retained")
		}
	})
	t.Run("short-query-values", func(t *testing.T) {
		const redirect = "https://www.google.com/url?sa=t&rct=j&esrc=s&source=web&url=https%3A%2F%2Fvideo.example%2Fchannel"
		for _, tc := range []struct {
			link          string
			descriptive   bool
			title         string
			wantProtected bool
		}{
			{redirect, true, "Stay Tuned Show", false},
			{redirect, false, "Stay Tuned Show", true},
			{"https://media.example/one.mp3?key=1", true, "Episode 1", false},
			{"https://media.example/one.mp3?key=sample", true, "A sample show", true},
			{"https://media.example/one.mp3?token=Ab3dE5fG7hJ9kL1mN", true, "Ab3dE5fG7hJ9kL1mN", true},
			{"https://media.example/one.mp3?ref=Ab3dE5fG7hJ9kL1mN", true, "Ab3dE5fG7hJ9kL1mN", false},
			{"https://media.example/one.mp3#t=12s", true, "Stay Tuned Show", false},
		} {
			f, e := parseFeedScoped([]byte(feed(`<link>`+html.EscapeString(tc.link)+`</link>`, `<description><![CDATA[<a href="`+html.EscapeString(tc.link)+`">x</a>]]></description>`)), nil, base)
			catMust(t, e)
			f.Channel.Title = tc.title
			m := &PodcastMeta{Title: tc.title, FeedURL: base, descriptiveMetadata: tc.descriptive}
			classifyFeedPrivacy(m, collectFeedPrivacy(f, base, base))
			if !m.metadataClassified {
				t.Fatalf("%s: not classified", tc.link)
			}
			if protected := podcastLabel(m) != tc.title; protected != tc.wantProtected {
				t.Errorf("%s (descriptive %t): title %q protected=%t, want %t", tc.link, tc.descriptive, tc.title, protected, tc.wantProtected)
			}
		}
	})
}
