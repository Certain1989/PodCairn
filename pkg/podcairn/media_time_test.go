package podcairn

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMediaCheckLimit(t *testing.T) {
	for size, want := range map[int64]time.Duration{
		1:         5 * time.Minute,
		60 << 20:  13 * time.Minute,
		480 << 20: time.Hour,
		4 << 30:   time.Hour,
	} {
		if got := mediaCheckLimit(size); got != want {
			t.Fatal(size, got, want)
		}
	}
}

// A file whose check runs out of time is kept after its one download.
func TestMediaCheckOutOfTime(t *testing.T) {
	ctx := t.Context()
	limit := mediaCheckLimit
	defer func() { mediaCheckLimit = limit }()
	mediaCheckLimit = func(int64) time.Duration { return time.Nanosecond }
	r, _, _ := syntheticArchive(t)
	raw := syntheticMPEG(200)
	downloads := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/feed") {
			return syntheticResponse(req, []byte(fmt.Sprintf(`<rss><channel><title>Show</title><item><guid>g1</guid><title>One</title><pubDate>Mon, 02 Jan 2023 15:04:01 +0000</pubDate><enclosure url="https://example.invalid/1.mp3" type="audio/mpeg" length="%d"/></item></channel></rss>`, len(raw))), "application/rss+xml"), nil
		}
		downloads++
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://example.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var phase, reason string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.phase,p.reason FROM episodes e JOIN protected_originals p USING(episode_id)`).Scan(&phase, &reason)
	}))
	if phase != "archived" || reason != "media-inspection-limit" || downloads != 1 {
		t.Fatal(phase, reason, downloads)
	}
	catalogueCount(t, r.catalogue, "media_assessments", 0)
}
