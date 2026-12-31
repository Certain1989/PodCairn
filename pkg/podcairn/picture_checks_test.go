package podcairn

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Every picture is decoded when it arrives. A feed is then built without
// decoding any, also right after a restart.
func TestPicturesDecodedOnceNative(t *testing.T) {
	ctx := t.Context()
	config, media, _ := unpackReleasedArchive(t, "v2.0.0-beta.7")
	cfg := remapConfig(config, media, "shared")
	open := func() (*archiveRoots, *rssTestGateway) {
		r, _, e := openStartupArchive(ctx, cfg, false, false)
		catMust(t, e)
		return r, newRSSNativeTLS(t, r)
	}
	r, g := open()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM picture_checks`); return e }))
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE source_url=?`, sampleFeed).Scan(&id)
	}))
	credential := g.action(t, "/podcasts/"+publicID(id)+"/distribution", "create", "", http.StatusOK)
	first := g.feed(t, id, credential, 5)
	// The archive had no results, so this feed had to find them out.
	results := func(use string) (n int) {
		t.Helper()
		if !r.results.finish(ctx) {
			t.Fatal("not stored")
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(`+use+`) FROM picture_checks WHERE podcast_id=? AND rules=?`, id, pictureRules).Scan(&n)
		}))
		return n
	}
	if results("servable") == 0 {
		t.Fatal("no results stored")
	}
	// What the newest episode and its pictures need is found out on arrival.
	newer := true
	client := followRedirects(sampleSource(t, &newer))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	sampleDownload(t, r, client, id)
	if results("whole") == 0 {
		t.Fatal("embedded picture not remembered")
	}
	g.delivery.stopAndWait()
	catMust(t, r.Close())

	r, g = open()
	defer r.Close()
	coverDecode.Lock()
	defer coverDecode.Unlock()
	if next := g.feed(t, id, credential, 6); len(next.Channel.Items) != len(first.Channel.Items)+1 {
		t.Fatal("episodes missing")
	}
}

func TestPictureResults(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	hash := func(c string) string { return strings.Repeat(c, 64) }
	calls := 0
	check := func(ctx context.Context, use pictureUse, c string, result error) error {
		return checkPicture(ctx, use, hash(c), errCover, func() error { calls++; return result })
	}
	work := r.withPictureResults(ctx, testPodcastID)
	for range 2 {
		if check(work, pictureServable, "a", nil) != nil || !errors.Is(check(work, pictureServable, "b", errCover), errCover) {
			t.Fatal("wrong result")
		}
	}
	if calls != 2 {
		t.Fatal("known pictures examined again", calls)
	}
	// Another question about the same bytes is not answered by this result.
	if !errors.Is(check(work, pictureWhole, "a", errCover), errCover) || calls != 3 {
		t.Fatal("results mixed up")
	}
	// Neither a failure to look nor a cancelled request is a result.
	for range 2 {
		if !errors.Is(check(work, pictureWhole, "c", errBodyRead), errBodyRead) {
			t.Fatal("failure hidden")
		}
	}
	cancelled, cancel := context.WithCancel(work)
	cancel()
	if check(cancelled, pictureServable, "a", nil) == nil {
		t.Fatal("cancelled work continued")
	}
	if calls != 5 {
		t.Fatal(calls)
	}
	catalogueCount(t, r.catalogue, "picture_checks", 0) // waits for more
	stored := func() {
		t.Helper()
		if !r.results.finish(ctx) {
			t.Fatal("not stored")
		}
	}
	stored()
	catalogueCount(t, r.catalogue, "picture_checks", 2)

	work = r.withPictureResults(ctx, testPodcastID)
	if check(work, pictureServable, "a", errCover) != nil || !errors.Is(check(work, pictureServable, "b", nil), errCover) || calls != 5 {
		t.Fatal("results lost")
	}
	// Results of other checks do not count.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE picture_checks SET rules=rules+1`); return e }))
	work = r.withPictureResults(ctx, testPodcastID)
	if check(work, pictureServable, "b", nil) != nil || calls != 6 {
		t.Fatal("outdated result used")
	}
	stored()
	catalogueCount(t, r.catalogue, "picture_checks", 2)
	// Without an archive at hand every picture is examined.
	if check(ctx, pictureServable, "b", nil) != nil || calls != 7 {
		t.Fatal(calls)
	}
}

// Notes that no longer fit must not push out the proofs of pictures, and a
// kept note comes back unchanged.
func TestCompanionProofCache(t *testing.T) {
	c := companionProofCache{entries: map[companionProofKey]*list.Element{}}
	key := func(id string) companionProofKey { return companionProofKey{id: id} }
	now := time.Now()
	add := func(p companionProof) { now = now.Add(time.Second); p.checked = now; c.keep(p, 5) }
	add(companionProof{key: key("picture"), allowed: true})
	text := strings.Repeat("<p>synthetic note</p>", 1000)
	packed := companionProof{key: key("note"), allowed: true, excerpt: text}.pack()
	if packed.excerpt != "" || len(packed.packed) == 0 || len(packed.packed) > len(text)/10 {
		t.Fatal("note not compressed")
	}
	add(packed)
	if p, e := c.entries[key("note")].Value.(companionProof).unpack(); e != nil || p.excerpt != text || !p.allowed {
		t.Fatal("note changed", e)
	}
	for _, id := range []string{"1", "2", "3"} {
		add(companionProof{key: key(id), packed: make([]byte, rssNoteCacheBytes/2)})
	}
	if c.entries[key("picture")] == nil || c.entries[key("note")] != nil || c.entries[key("1")] != nil || c.entries[key("3")] == nil || c.noteBytes != rssNoteCacheBytes {
		t.Fatal("wrong proofs dropped", len(c.entries), c.noteBytes)
	}
	for _, id := range []string{"4", "5", "6"} {
		add(companionProof{key: key(id)})
	}
	if len(c.entries) != 5 || c.entries[key("picture")] != nil || c.entries[key("6")] == nil {
		t.Fatal("count not bounded", len(c.entries))
	}
}

// What makes a copy of a picture possible is part of every stored result. If
// one of these limits changes, raise pictureRules together with it, so that the
// results found out with the earlier ones are not used any more.
func TestPictureRulesRevision(t *testing.T) {
	const want = "2: 25000000 blocks, 5242880 and 67108864 bytes, 16384x3906 true, 16385x1 false, 8000x8001 false"
	got := fmt.Sprintf("%d: %d blocks, %d and %d bytes, 16384x3906 %t, 16385x1 %t, 8000x8001 %t", pictureRules, maxRasterBlocks, maxCoverBytes, maxArtworkInputBytes, coverDimensions(16384, 3906), coverDimensions(16385, 1), coverDimensions(8000, 8001))
	if got != want {
		t.Fatal(got)
	}
}

// Results of an earlier revision are found out anew.
func TestEarlierPictureResultsAreNotUsed(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	hash := strings.Repeat("a", 64)
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO picture_checks(podcast_id,sha256,rules,whole,servable) VALUES(?,?,?,1,1)`, testPodcastID, hash, pictureRules-1)
		return e
	}))
	examined := 0
	for range 2 {
		ctx := r.withPictureResults(t.Context(), testPodcastID)
		if knownPicture(ctx, pictureServable, hash) {
			t.Fatal("an earlier result is used")
		}
		if e := checkPicture(ctx, pictureServable, hash, errCover, func() error { examined++; return errCover }); !errors.Is(e, errCover) {
			t.Fatal(e)
		}
	}
	if examined != 1 || !r.results.finish(t.Context()) {
		t.Fatal("examined", examined)
	}
}
