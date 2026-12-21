package podcairn

import (
	"strings"
	"testing"
)

// Some hosts declare chapter files with href instead of the specified url.
func TestPodcastChaptersHrefFallback(t *testing.T) {
	const base = "https://publisher.example/show/feed.xml"
	for _, tc := range []struct{ attrs, want string }{
		{`href="https://publisher.example/one/chapters.json"`, "https://publisher.example/one/chapters.json"},
		{`url="https://publisher.example/url.json" href="https://publisher.example/href.json"`, "https://publisher.example/url.json"},
		{`href="https://publisher.example/href.json" url="https://publisher.example/url.json"`, "https://publisher.example/url.json"},
	} {
		body := `<rss xmlns:podcast="` + podcastNamespace + `"><channel><title>Show</title><item><guid>one</guid><title>One</title><enclosure url="https://media.example/one.mp3" type="audio/mpeg"/><podcast:chapters ` + tc.attrs + ` type="application/json+chapters"/></item></channel></rss>`
		f, e := parseFeedScoped([]byte(body), nil, base)
		catMust(t, e)
		if js := f.Channel.Items[0].CompanionJSON; !strings.Contains(js, `"URL":"`+tc.want+`"`) {
			t.Errorf("%s: %s", tc.attrs, js)
		}
	}
}
