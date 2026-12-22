package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func companionPendingFixture(t *testing.T, item string) (*archiveRoots, string) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	example := filepath.Join(media, "Example")
	catMust(t, os.Mkdir(example, 0750))
	catMust(t, os.Chmod(example, 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + item + `</item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), f))
	return r, media
}
func TestCompanionBeforeAudio(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	seen := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		seen++
		return syntheticResponse(req, []byte("Synthetic transcript"), "text/plain"), nil
	})
	ids, e := dueCompanionPodcasts(ctx, r.catalogue, time.Now())
	catMust(t, e)
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if len(ids) != 1 || ids[0] != testPodcastID || seen != 1 || done {
		t.Fatal("available companion blocked by pending audio")
	}
	catalogueCount(t, r.catalogue, "companion_assets", 1)
	var state string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT state FROM companion_assets`).Scan(&state)
	}))
	if state != "retained" {
		t.Fatal("companion not durably retained")
	}
	// Retirement must not discard a companion-only archive via empty removal.
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if e = removeEmptySubscription(ctx, r, testPodcastID, m.Generation); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("empty removal accepted despite retained companion", e)
	}
	catalogueCount(t, r.catalogue, "companion_assets", 1)
}

func TestDuplicateCompanionDeclarations(t *testing.T) {
	ctx := t.Context()
	decl := `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`
	r, _ := companionPendingFixture(t, strings.Repeat(decl, maxEpisodeCompanionDeclarations+1))
	catalogueCount(t, r.catalogue, "companion_limits", 0)
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + decl + `</item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), f))
	var n int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_limits WHERE podcast_id=?`, testPodcastID).Scan(&n)
	}))
	if n != 0 {
		t.Error("resolved duplicate declaration overflow remains permanent")
	}
}

func TestPrivateWebPOriginal(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.webp"/>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	imagePath := filepath.Join(t.TempDir(), "art.webp")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", "-c:v", "libwebp", imagePath)
	mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", imagePath, "-f", "null", "-")
	art, e := os.ReadFile(imagePath)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, art, "image/webp"), nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var state, id, hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT state,asset_id,sha256 FROM companion_assets WHERE kind='artwork' AND storage_kind='file'`).Scan(&state, &id, &hash)
	}))
	if state != "retained" || hash != catalogueDigest(art) || !bytes.Equal(testCompanionOriginal(t, r, id), art) {
		t.Fatal("original WebP not preserved")
	}
	shown, mime, e := testFileCompanionContent(ctx, r, id)
	if e != nil || mime != "image/jpeg" || !bytes.HasPrefix(shown, []byte{0xff, 0xd8}) || bytes.Contains(shown, []byte("WEBP")) {
		t.Fatal("no clean copy of the WebP original", mime, e)
	}
	if qualifyCoverOriginal(art[:len(art)-1], maxCompanionBytes) == nil {
		t.Fatal("truncated WebP accepted")
	}
}

func TestRSSObsoleteNoteHistory(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, "")
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	body := []byte("Synthetic older note")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?) INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) SELECT printf('%064x',n),?,?,'notes',printf('inline:synthetic-%d',n),'text/plain','',0,0,'retained','inline',?,? FROM seq`, maxRSSCompanionRefs+1, testPodcastID, j.id, body, catalogueDigest(body))
		return e
	}))
	refs, e := loadCompanionRSSRefs(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if len(refs[j.id]) != 1 {
		t.Fatal("obsolete notes consume delivery capacity")
	}
	catalogueCount(t, r.catalogue, "companion_assets", maxRSSCompanionRefs+1)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	doc := g.feed(t, testPodcastID, cred, 1)
	if doc.Channel.Items[0].Description != string(body) {
		t.Fatal("current qualified notes missing from complete feed")
	}

	// Verify the deterministic keyset fallback, without a historic-row cap.
	next, e := nextCompanionRSSRef(ctx, r.catalogue, testPodcastID, j.id, refs[j.id][0])
	catMust(t, e)
	if next.id <= refs[j.id][0].id {
		t.Fatal("historic fallback order changed")
	}
}

func TestCompanionSharedRetry(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/a.txt" type="text/plain"/><podcast:transcript url="https://example.invalid/b.txt" type="text/plain"/>`)
	seen := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		seen++
		resp := syntheticResponse(req, []byte("Unavailable"), "text/plain")
		resp.StatusCode = http.StatusServiceUnavailable
		resp.Header.Set("Retry-After", "600")
		return resp, nil
	})
	_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	if e == nil || seen != 1 {
		t.Fatal("failed response not observed", e, seen)
	}
	if e = nativeRetryGate(ctx, r.catalogue, testPodcastID, "media", time.Now()); !errors.Is(e, errUpstreamDeferred) {
		t.Fatal("audio bypassed shared retry", e)
	}
	ids, e := dueCompanionPodcasts(ctx, r.catalogue, time.Now())
	catMust(t, e)
	if len(ids) != 0 {
		t.Fatal("companion ready during shared retry")
	}
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	if !errors.Is(e, errUpstreamDeferred) || seen != 1 {
		t.Fatal("companion bypassed shared retry", e, seen)
	}
}

func TestDistinctCompanionOverflowRecovery(t *testing.T) {
	ctx := t.Context()
	var declarations strings.Builder
	for i := 0; i < maxEpisodeCompanionDeclarations; i++ {
		fmt.Fprintf(&declarations, `<podcast:transcript url="https://example.invalid/transcript-%d.txt" type="text/plain"/>`, i)
	}
	a := `<podcast:transcript url="omitted-a.txt" type="text/plain"/>`
	b := `<podcast:transcript url="https://example.invalid/omitted-b.txt" type="text/plain"/>`
	r, _ := companionPendingFixture(t, declarations.String()+a+b+b)
	catalogueCount(t, r.catalogue, "companion_overflow", 2)
	catalogueCount(t, r.catalogue, "companion_limits", 0)
	catalogueCount(t, r.catalogue, "companion_declarations", maxEpisodeCompanionDeclarations)
	refresh := func(decl string, other string) {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + decl + `</item>` + other + `</channel></rss>`))
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), f))
	}
	refresh("", `<item><title>Another episode</title><guid>different-episode</guid><enclosure url="https://example.invalid/other.mp3" type="audio/mpeg"/>`+a+b+`</item>`)
	catalogueCount(t, r.catalogue, "companion_overflow", 2)
	refresh(a, "")
	catalogueCount(t, r.catalogue, "companion_overflow", 1)
	refresh(b, "")
	catalogueCount(t, r.catalogue, "companion_overflow", 0)
	catalogueCount(t, r.catalogue, "companion_declarations", maxEpisodeCompanionDeclarations+4)
	// The private context was incomplete when overflow occurred. Recovering
	// acquisition evidence never loosens the unrelated disclosure boundary.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		v, e := contextRestricted(ctx, q, testPodcastID)
		if e == nil && !v {
			t.Fatal("privacy history cleared")
		}
		return e
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
