package podcairn

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// A form value that is not a known action never reaches the log.
func TestUnknownRSSActionNotLogged(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	g := newRSSNativeTLS(t, r)
	log := captureLog(t)
	const private = "https://feeds.example/rss?token=synthetic-action"
	for _, path := range []string{"/settings/distribution", "/podcasts/" + publicID(testPodcastID) + "/distribution"} {
		for _, action := range []string{private, "prepare-" + private, ""} {
			code, _, b := g.exchange(t, "POST", path, rssTestCredential{}, nil, url.Values{"action": {action}})
			if code != 400 || strings.Contains(string(b), "synthetic-action") {
				t.Error("unknown action", code)
			}
		}
	}
	if strings.Contains(log.String(), "synthetic-action") {
		t.Fatal("form value logged")
	}
}

// Attempts that wait for the podcast count towards the patience of a feed
// request, not only the pauses between them.
func TestFeedPatienceCountsWaiting(t *testing.T) {
	r, _, _, id, _ := deletionFixture(t)
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	unlock, ok := tryLockPodcast(id)
	if !ok {
		t.Fatal("podcast busy")
	}
	defer unlock()
	start := time.Now()
	code, _, _ := g.exchangeWithin(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil, time.Minute)
	// One second of patience allows one more attempt after the first.
	if took := time.Since(start); code != 503 || took > 2*sharePodcastWait+4*time.Second {
		t.Fatal(code, took)
	}
}
