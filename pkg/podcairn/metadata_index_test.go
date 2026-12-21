package podcairn

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

func TestMetadataIndexEquivalentAndScoped(t *testing.T) {
	for _, descriptive := range []bool{false, true} {
		t.Run(fmt.Sprint(descriptive), func(t *testing.T) {
			ctx, closeScope := withMetadataScope(t.Context())
			defer closeScope()
			entries := []EpisodeEntry{
				{GUID: "1234", EnclosureURL: "https://example.invalid/audio?episode=42"},
				{GUID: "synthetic-history-witness", EnclosureURL: "https://example.invalid/token/synthetic%2520marker"},
				{GUID: "synthetic-other-witness", EnclosureURL: "https://example.invalid/audio?key=xy&token=prefix123456789&sig=prefix123456789long"},
				{GUID: "synthetic-unicode-witness", EnclosureURL: "https://example.invalid/audio?token=gr%C3%BC%C3%9Fe"},
			}
			memory := PodcastMeta{descriptiveMetadata: descriptive, FeedURL: "https://example.invalid/feed"}
			disk := memory
			classifyMetadata(&memory, &EpisodeIndex{Episodes: entries})
			if !memory.metadataClassified {
				t.Fatal("memory fixture did not qualify")
			}
			b := newMetadataBuilder(ctx, descriptive)
			defer b.close()
			b.limit = 1
			add := func(raw string, kind locatorEvidence) {
				if !collectMetadataLocator(&disk, raw, kind, b.secret, func(v string) bool { return b.add(v, true) }) {
					t.Fatal("index build failed", b.err)
				}
			}
			add(disk.FeedURL, evidenceLocator)
			for _, v := range entries {
				add(v.EnclosureURL, evidenceLocator)
				add(v.GUID, evidenceGUID)
			}
			catMust(t, b.finish(&disk))
			if disk.metadataIndex == nil || !disk.metadataClassified {
				t.Fatal("spill did not occur")
			}
			for _, v := range []string{"ordinary narration", "synthetic marker", "synthetic%20marker", "synthetic-history-witness", "before xy after", "prefix123456789long", "prefix123456789", "prefix123456780", "GRÜßE", "gr%C3%BC%C3%9Fe", "Episode 1234", "Episode 42", "https://example.invalid/audio", "https://other.invalid/reference"} {
				if publicText(&disk, v, "held") != publicText(&memory, v, "held") {
					t.Fatalf("label policy differs for synthetic fixture %q", v)
				}
				p, q := passthroughMetadata{ctx: ctx, meta: &disk}, passthroughMetadata{ctx: ctx, meta: &memory}
				if p.notes(v) != q.notes(v) {
					t.Fatalf("notes policy differs for synthetic fixture %q", v)
				}
				if metadataContainsSecret(ctx, &disk, strings.ToLower(v)) != metadataContainsSecret(ctx, &memory, strings.ToLower(v)) {
					t.Fatalf("matching differs for synthetic fixture %q", v)
				}
			}
			for k := range memory.privateNoteURLs {
				if !metadataKnownURL(ctx, &disk, k) {
					t.Fatal("source URL missing")
				}
			}
			release, ok := retainMetadataIndex(&disk)
			if !ok {
				t.Fatal("could not retain worker snapshot")
			}
			closeScope()
			if disk.metadataIndex.refs.Load() != 1 || metadataContainsSecret(t.Context(), &disk, "ordinary narration") {
				t.Fatal("worker reference lost")
			}
			release()
			if disk.metadataIndex.refs.Load() != 0 || !metadataContainsSecret(t.Context(), &disk, "ordinary narration") || !metadataKnownURL(t.Context(), &disk, "unrelated.invalid/notes") {
				t.Fatal("closed index must fail closed")
			}
		})
	}
}

func TestRSSLargeCompletePrivateEvidence(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	const label = "Synthetic Late Credential"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO private_locators SELECT ?, 'https://example.invalid/synthetic/?token=synthetic'||printf('%08x',x), 'locator' FROM seq`, maxDescriptiveSecrets+1, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE podcasts SET title='Readable archive' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`UPDATE episodes SET title=? WHERE episode_id=?`, label, j.id)
		return e
	}))
	doc := g.feed(t, testPodcastID, cred, 1)
	if doc.Channel.Title != "Readable archive" || doc.Channel.Items[0].Title != label {
		t.Fatal("complete large history lost descriptive metadata")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{"https://example.invalid/z?token=Synthetic%20Late%20Credential": true})
	}))
	doc = g.feed(t, testPodcastID, cred, 1)
	if doc.Channel.Title != "Readable archive" || doc.Channel.Items[0].Title != "Episode" {
		t.Fatal("newly retained private evidence did not invalidate earlier presentation")
	}
}

// A title that embeds the inspected episode's own GUID discloses nothing the
// GUID does not; a private value reaching beyond it, another episode's GUID
// and conservative-redaction subscriptions keep matching.
func TestOwnGUIDInsideMetadataText(t *testing.T) {
	for _, descriptive := range []bool{false, true} {
		t.Run(fmt.Sprint(descriptive), func(t *testing.T) {
			ctx, closeScope := withMetadataScope(t.Context())
			defer closeScope()
			entries := []EpisodeEntry{
				{GUID: "synthetic-ep-280", EnclosureURL: "https://example.invalid/ep-280.mp3"},
				{GUID: "synthetic-ep-280-hidden", EnclosureURL: "https://example.invalid/hidden.mp3"},
				{GUID: "synthetic-other-witness", EnclosureURL: "https://example.invalid/other.mp3"},
			}
			memory := PodcastMeta{descriptiveMetadata: descriptive, FeedURL: "https://example.invalid/feed"}
			disk := memory
			classifyMetadata(&memory, &EpisodeIndex{Episodes: entries})
			b := newMetadataBuilder(ctx, descriptive)
			defer b.close()
			b.limit = 1
			for _, v := range entries {
				if !collectMetadataLocator(&disk, v.GUID, evidenceGUID, b.secret, func(v string) bool { return b.add(v, true) }) {
					t.Fatal("index build failed", b.err)
				}
			}
			catMust(t, b.finish(&disk))
			for _, m := range []*PodcastMeta{&memory, &disk} {
				if !m.metadataClassified {
					t.Fatal("fixture did not qualify")
				}
				embedded := "synthetic-ep-280-2026-12-11 final"
				if !metadataContainsSecret(ctx, m, embedded) {
					t.Fatal("fixture GUID is not a private value")
				}
				m.episodeGUID = "Synthetic-EP-280"
				if metadataContainsSecret(ctx, m, embedded) == descriptive {
					t.Fatalf("own GUID inside text: descriptive=%v", descriptive)
				}
				for _, v := range []string{"synthetic-ep-280-hidden", "title synthetic-other-witness"} {
					if !metadataContainsSecret(ctx, m, v) {
						t.Fatalf("private value %q exempted", v)
					}
				}
				m.episodeGUID = ""
			}
		})
	}
}
