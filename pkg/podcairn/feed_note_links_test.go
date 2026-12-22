package podcairn

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Publishers often lose the space between a link and the next word. The
// resulting address looks opaque but is what every reader of the notes sees,
// so it must not hide the notes that contain it. A value of the
// subscription's own addresses stays private in the same notes.
func TestPublisherNoteLinksStayReadable(t *testing.T) {
	const own = "Zx9Yw8Vu7Ts6Rq5Pn4Mk"
	for _, private := range []bool{false, true} {
		source := "https://feeds.example/show/rss"
		if private {
			source = "https://feeds.example/show/" + own + "/rss"
		}
		notes := []struct {
			text string
			ok   bool
		}{
			{"Music: https://music.example/track?isrc=AB1CD2300456Artist: Someone", true},
			{"Watch https://video.example/channel/UCab3dE5fG7-hJ9kL1mN3pQAlso new", true},
			{"Sources https://posts.example/posts/sources-for-21-165265269Voice", true},
			{`<p>See <a href="https://out.example/l?u=https%3A%2F%2Fsite.example%2Fpage">the page</a></p>`, true},
			{"Manage at https://account.example/feed?token=listener-secret", false},
			{"Leave at https://account.example/token/listener-secret", false},
			{"Again " + own, !private},
		}
		var items strings.Builder
		for i, n := range notes {
			fmt.Fprintf(&items, `<item><guid>recording-%d</guid><title>Part %d</title><description><![CDATA[%s]]></description><enclosure url="https://media.example/%d.mp3" type="audio/mpeg"/></item>`, i, i, n.text, i)
		}
		feed, e := parseFeedScoped([]byte(`<rss><channel><title>Notes Show</title>`+items.String()+`</channel></rss>`), nil, source)
		catMust(t, e)
		meta := &PodcastMeta{Title: feed.Channel.Title, FeedURL: source, descriptiveMetadata: true}
		classifyFeedPrivacy(meta, collectFeedPrivacy(feed, source, source))
		if !meta.metadataClassified || podcastLabel(meta) != "Notes Show" {
			t.Fatal("feed not classified")
		}
		for i, n := range notes {
			_, e := publisherNoteHTMLScoped(&passthroughMetadata{ctx: t.Context(), meta: meta}, []byte(feed.Channel.Items[i].Description), source, true)
			if (e == nil) != n.ok {
				t.Errorf("private feed %t, note %d: %v, want readable %t", private, i, e, n.ok)
			}
		}
	}
}

// A media or artwork address that repeats the show's own name in an ordinary
// parameter must not hide the show's title.
func TestReadableQueryWordsKeepTitle(t *testing.T) {
	for value, secret := range map[string]bool{
		"careful-synthetic-show": false, "careful+synthetic+show+2026": false, "Careful Synthetic Show": false,
		"Ab3dE5fG7hJ9kL1mN3pQ": true, "listener@private.example": true, "singleunbrokenphrase": true,
		"careful-synthetic-918273645546": true, "abcdefabcdefabcdefabcdef": true, "hvQpZr-xxKwTn-bbLsMd": true,
	} {
		if got := descriptiveSecretValue("name", value); got != secret {
			t.Errorf("%q secret %t, want %t", value, got, secret)
		}
		if !descriptiveSecretValue("token", value) {
			t.Errorf("%q under a credential name is not protected", value)
		}
	}
	meta := &PodcastMeta{Title: "Careful-Synthetic-Show", FeedURL: "https://feeds.example/rss", descriptiveMetadata: true}
	classifyMetadata(meta, &EpisodeIndex{Episodes: []EpisodeEntry{{EnclosureURL: "https://media.example/1.mp3?show=" + url.QueryEscape("careful-synthetic-show")}}})
	if podcastLabel(meta) != meta.Title {
		t.Fatal("show title hidden by its own name")
	}
}
