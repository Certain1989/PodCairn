package podcairn

import (
	"bytes"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// A tag that repeats the episode's own protected GUID, together with an
// uninterpreted proprietary text frame, is the publisher's own disclosure:
// the original is archived as public and delivered through authenticated RSS
// with ordinary HEAD and range behaviour. Another episode's GUID in the same
// position stays private.
func TestOwnerRuleOwnGUIDOriginalDelivered(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	encode := func(guid string) []byte {
		name := filepath.Join(t.TempDir(), "tagged.mp3")
		mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "libmp3lame", "-id3v2_version", "3", "-metadata", "title=Synthetic owner rule", "-metadata", "episode_guid="+guid, "-metadata", "comment=<b>Synthetic</b> notes https://example.org/notes?ref=feed", name)
		raw, e := os.ReadFile(name)
		catMust(t, e)
		return raw
	}
	own := sampleItem("synthetic-own-guid-2c71", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/own.mp3")
	other := sampleItem("synthetic-other-guid-8d02", "Other", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/other.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(own, other)))
	ownRaw := encode(own.GUID)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if j.ep.GUID != own.GUID || j.ep.IdentityKind != "guid" {
		t.Fatal("acquisition job lacks the episode identity")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(ownRaw), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("own GUID kept the original private")
	}
	next, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(encode(own.GUID)), next))
	w, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, next.id)
	catMust(t, e)
	if !w.protected {
		t.Fatal("another episode's GUID was delivered")
	}

	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	p := "/archive/" + testPodcastID + "/media/" + j.id
	if code, _, body := g.exchange(t, "GET", p, cred, nil, nil); code != 200 || !bytes.Equal(body, ownRaw) {
		t.Fatal("qualified original not delivered", code)
	}
	if code, h, body := g.exchange(t, "HEAD", p, cred, nil, nil); code != 200 || len(body) != 0 || h.Get("Content-Length") == "" {
		t.Fatal("HEAD", code)
	}
	if code, _, body := g.exchange(t, "GET", p, cred, http.Header{"Range": {"bytes=0-9"}}, nil); code != 206 || !bytes.Equal(body, ownRaw[:10]) {
		t.Fatal("range", code)
	}
	if code, _, _ := g.exchange(t, "GET", p, rssTestCredential{}, nil, nil); code == 200 {
		t.Fatal("unauthenticated enclosure delivered")
	}
	if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+next.id, cred, nil, nil); code != 404 {
		t.Fatal("private original delivered", code)
	}
}
