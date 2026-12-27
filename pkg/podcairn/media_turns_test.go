package podcairn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLongTurnsLetOthersGoFirst(t *testing.T) {
	r, _, media := syntheticArchive(t)
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	var order []string
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/feed") {
			show := strings.Split(req.URL.Path, "/")[1]
			feed := `<rss version="2.0"><channel><title>` + show + `</title>`
			for i := range 2 {
				feed += fmt.Sprintf(`<item><guid>%s-%d</guid><title>Part %d</title><enclosure url="https://media.invalid/%s/audio-%d" type="audio/mpeg"/></item>`, show, i, i, show, i)
			}
			return syntheticResponse(req, []byte(feed+`</channel></rss>`), "application/rss+xml"), nil
		}
		order = append(order, strings.Split(req.URL.Path, "/")[1])
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	long, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/long/feed")
	catMust(t, e)
	other, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/other/feed")
	catMust(t, e)
	s := newScheduler(ctx, &App{Roots: r, DataDir: media, Client: client, Heartbeat: NewPollHeartbeat()})
	s.applyMediaResult(&nativeMediaPass{coverDone: map[string]bool{}, inventoried: map[string]bool{}, companionDone: map[string]bool{}, blocked: map[string]bool{}}, mediaWorkResult{mediaWork: mediaWork{podcastID: long}, took: time.Hour})
	if rest := time.Until(s.mediaRest[long]); rest < 2*time.Hour || rest > 3*time.Hour {
		t.Fatal("a long turn has no consequence", rest)
	}
	s.mediaReady[long], s.mediaReady[other] = true, true
	s.acquireReady(newPassBudget())
	// The other podcast is served completely, and then nothing waits.
	if got := strings.Join(order, " "); got != "other other long long" {
		t.Fatal("wrong order of the turns: " + got)
	}
	if _, rests := s.mediaRest[long]; rests {
		t.Fatal("still resting after a short turn")
	}
	if restAfter(time.Minute) != 0 {
		t.Fatal("an ordinary turn leads to a rest")
	}
}

func TestBodyKeepsUpAverageSpeed(t *testing.T) {
	read := func(age time.Duration, used int64) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		b := &boundedBody{ReadCloser: io.NopCloser(strings.NewReader("synthetic")), ctx: ctx, cancel: cancel, remaining: 1 << 30, used: used, idle: time.Minute, began: time.Now().Add(-age)}
		defer b.Close()
		return b.Read(make([]byte, 4))
	}
	for _, v := range []struct {
		age  time.Duration
		used int64
		ok   bool
	}{
		{4 * time.Minute, 0, true},
		{6 * time.Minute, 1000, false},
		{6 * time.Minute, 2 << 20, true},
		{50 * time.Minute, 2 << 20, false},
		{50 * time.Minute, 20 << 20, true},
	} {
		n, e := read(v.age, v.used)
		if n != 4 || v.ok != (e == nil) || !v.ok && !errors.Is(e, errBodyRead) {
			t.Fatal("wrong decision about a body", v, n, e)
		}
	}
}
