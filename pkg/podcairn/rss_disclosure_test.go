package podcairn

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func taggedMP3(t *testing.T, text string) []byte {
	t.Helper()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	if string(raw[:3]) == "ID3" {
		t.Fatal("fixture already tagged")
	}
	body := "\x00" + text
	tag := []byte("ID3\x03\x00\x00\x00\x00\x00\x00TIT2\x00\x00\x00\x00\x00\x00")
	n := 10 + len(body)
	tag[8], tag[9] = byte(n>>7), byte(n&127)
	binary.BigEndian.PutUint32(tag[14:], uint32(len(body)))
	return append(append(tag, body...), raw...)
}

// An unchanged file is not evidence that its tags may be published. What was
// learned about its audio frames only saves reading them again.
func TestFeedNeedsCurrentDisclosureProof(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	raw := taggedMP3(t, "Synthetic marker 48151623")
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))

	var scan, stamp string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(final_scan,''),coalesce(final_stamp,'') FROM episodes WHERE episode_id=?`, j.id).Scan(&scan, &stamp)
	}))
	start, end, duration, ok := parseAudioScan(scan)
	if !ok || end != int64(len(raw)) || start <= 10 || duration == 0 || stamp == "" {
		t.Fatalf("audio frames not recorded: %q", scan)
	}

	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, id, cred, 1)
	media := "/archive/" + id + "/media/" + j.id
	get := func(path string) (int, string) {
		code, _, b := g.exchange(t, "GET", path, cred, nil, nil)
		return code, string(b)
	}

	// No proof can be made for a new context: the feed is not complete.
	restrict := func(value string) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return retainPrivateLocators(ctx, tx, id, map[string]bool{"https://media.invalid/x?token=" + value: true})
		}))
	}
	restrict("unrelated-value")
	fresh := func() *rssDelivery {
		d := newRSSDelivery(ctx, r, g.server.URL)
		t.Cleanup(d.stopAndWait)
		return d
	}
	d := fresh()
	item, e := d.episode(ctx, id, j.id)
	catMust(t, e)
	f, e := d.open(ctx, testPodcastID, item)
	catMust(t, e)
	defer f.close()
	if !d.trustStamp(f, item) {
		t.Fatal("stamp not trusted")
	}
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if allowed, e := d.archiveProof(expired, f, item); allowed || e == nil {
		t.Fatal("proof without time", allowed, e)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM delivery_checks`) // a stored result would be compared again
		return errors.Join(e, exactlyOne(tx.Exec(`UPDATE episodes SET final_scan=NULL WHERE episode_id=?`, j.id)))
	}))
	g.delivery.mu.Lock()
	g.delivery.proofBusy = busyProofs(g.delivery, item)
	g.delivery.mu.Unlock()
	if code, b := get("/archive/" + id + "/feed.xml"); code != 503 || strings.Contains(b, "<item>") {
		t.Fatal("feed delivered without a current proof", code)
	}
	g.delivery.mu.Lock()
	clear(g.delivery.proofBusy)
	g.delivery.mu.Unlock()
	g.feed(t, id, cred, 1)

	// Now the tag repeats a private value; neither route offers the file,
	// whether or not the frames have to be read again.
	restrict("48151623")
	for _, known := range []string{"", scan} {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.Exec(`UPDATE episodes SET final_scan=nullif(?,'') WHERE episode_id=?`, known, j.id))
		}))
		g.feed(t, id, cred, 0)
		if code, _ := get(media); code != 404 {
			t.Fatal("restricted recording delivered", code)
		}
	}
}

// busyProofs marks the proof of item under the current context as running.
func busyProofs(d *rssDelivery, item rssFile) map[rssProofKey]bool {
	busy := map[rssProofKey]bool{}
	for k := range d.verified.entries {
		if k.digest == item.hash {
			busy[rssProofKey{k, "", item.mime, item.published, item.proofContext, item.ordinal}] = true
		}
	}
	return busy
}
