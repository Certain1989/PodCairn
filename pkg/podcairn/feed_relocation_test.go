package podcairn

import (
	"net/http"
	"testing"
)

func TestFeedRelocationIndications(t *testing.T) {
	const requested = "https://example.invalid/start"
	const effective = "https://publisher.invalid/current/feed"
	for _, tc := range []struct {
		name, decl, status, target string
		permanent, temporary       bool
	}{
		{"none", "", "", "", false, false},
		{"permanent", "", "permanent", effective, true, false},
		{"temporary", "", "temporary", "", false, true},
		{"temporary-publisher", `<i:new-feed-url>https://other.invalid/feed</i:new-feed-url>`, "temporary-publisher", "https://other.invalid/feed", false, true},
		{"mixed", "", "mixed", "", true, true},
		{"relative", `<i:new-feed-url xml:base="../">next/feed?key=synthetic-marker</i:new-feed-url>`, "publisher", "https://publisher.invalid/next/feed?key=synthetic-marker", false, false},
		{"consistent", `<i:new-feed-url>` + effective + `</i:new-feed-url>`, "consistent", effective, true, false},
		{"conflict", `<i:new-feed-url>https://other.invalid/feed</i:new-feed-url>`, "conflicting", "", true, false},
		{"duplicate-conflict", `<i:new-feed-url>https://other.invalid/feed</i:new-feed-url><i:new-feed-url>https://different.invalid/feed</i:new-feed-url>`, "conflicting", "", false, false},
		{"invalid", `<i:new-feed-url>http://other.invalid:8080/feed</i:new-feed-url>`, "invalid", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<rss xmlns:i="` + itunesNS + `"><channel><title>Archive</title>` + tc.decl + `</channel></rss>`
			f, e := parseFeedScoped([]byte(body), http.Header{}, effective)
			catMust(t, e)
			f.redirectRefs = &feedReferenceEvidence{redirectPermanent: tc.permanent, redirectTemporary: tc.temporary}
			h := feedRelocationHint(f, requested, effective)
			if h.status != tc.status || h.target != tc.target {
				t.Fatalf("indication %#v expected %s %s", h, tc.status, tc.target)
			}
			if tc.name == "relative" {
				refs := collectFeedPrivacy(f, requested, effective)
				if _, ok := refs.refs["next/feed?key=synthetic-marker"]; !ok {
					t.Fatal("raw declaration not protected")
				}
			}
		})
	}
}
