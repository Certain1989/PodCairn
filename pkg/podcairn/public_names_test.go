package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogem/id3v2/v2"
)

func TestPublicPathNames(t *testing.T) {
	m := &PodcastMeta{Title: "The Podcast Workshop", FeedURL: "https://example.invalid/podcast-workshop/feed.xml", ImageURL: "https://example.invalid/podcast-workshop/cover.png"}
	ep := EpisodeEntry{GUID: "synthetic-episode-guid", Title: "Episode 1", EnclosureURL: "https://example.invalid/audio/1"}
	idx := &EpisodeIndex{Episodes: []EpisodeEntry{ep}}
	classifyMetadata(m, idx)
	if publicFolderName(m) != "podcast" || episodeLabel(m, &ep) != "Episode" {
		t.Fatal("conservative path protection changed")
	}
	m.descriptiveMetadata = true
	classifyMetadata(m, idx)
	if podcastLabel(m) != m.Title || publicFolderName(m) != "the-podcast-workshop" || episodeLabel(m, &ep) != ep.Title || publicFilenameTitle(m, &ep) != ep.Title {
		t.Fatal("public descriptive path overlap suppressed names")
	}
	idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: "synthetic-private-guid", EnclosureURL: "https://synthetic-user:synthetic-password@example.invalid/auth/synthetic%2Dpath?key=synthetic%2Dquery"})
	classifyMetadata(m, idx)
	for _, s := range []string{"synthetic-private-guid", "synthetic-user", "synthetic-password", "synthetic-path", "synthetic-query", "synthetic%2Dquery", m.FeedURL, "https://unrelated.invalid/x", "bad\nlabel"} {
		if publicText(m, s, "held") != "held" {
			t.Fatal("explicit private value or unsafe label was accepted")
		}
	}
	// Typical unmarked high-entropy path credentials are also filtered.
	idx.Episodes = append(idx.Episodes, EpisodeEntry{EnclosureURL: "https://media.invalid/AbC7f9e2A4b6C8d0E2f4a6b8c0d2e4f6/episode.mp3"})
	classifyMetadata(m, idx)
	if publicText(m, "AbC7f9e2A4b6C8d0E2f4a6b8c0d2e4f6", "held") != "held" {
		t.Fatal("opaque token not filtered")
	}
	m.Title = "Synthetic Path"
	if publicFolderName(m) != "podcast" {
		t.Fatal("normalized private path was accepted")
	}
	idx.MetadataHistoryUnknown = true
	classifyMetadata(m, idx)
	if publicText(m, "Safe label", "held") != "held" {
		t.Fatal("incomplete privacy context accepted")
	}
}

func TestPremiumSubscriptionLifecycle(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	var cover bytes.Buffer
	catMust(t, png.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	feed := bytes.ReplaceAll(nativeTestFeed(1), []byte("Synthetic archive"), []byte("The Podcast Workshop"))
	feed = bytes.ReplaceAll(feed, []byte("/audio/1"), []byte("/audio/1?signature=synthetic-audio-secret&amp;episode=1"))
	feed = bytes.ReplaceAll(feed, []byte("/art.png"), []byte("/art.png?token=synthetic-art-secret"))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/podcast-workshop/auth/synthetic-subscription-secret/feed.xml", "/other/podcast-workshop/feed.xml", "/strict/podcast-workshop/feed.xml":
			return syntheticResponse(req, feed, "application/rss+xml"), nil
		case "/art.png":
			return syntheticResponse(req, cover.Bytes(), "image/png"), nil
		case "/audio/1":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("unexpected synthetic request")
			return nil, nil
		}
	})
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	page := request(h, protectedRequest("GET", "/add", nil))
	if page.Code != 200 || !strings.Contains(page.Body.String(), `name="strict_metadata" value="yes"`) {
		t.Fatal("metadata privacy choice not rendered")
	}
	loc := "https://media.invalid/podcast-workshop/auth/synthetic-subscription-secret/feed.xml?token=synthetic-feed-secret"
	if w := inlinePost(h, "/podcasts", session, url.Values{"url": {loc}, "strict_metadata": {"yes", "yes"}}); w.Code != 400 {
		t.Fatal("ambiguous privacy choice accepted")
	}
	p := inlineReply(t, inlinePost(h, "/podcasts", session, url.Values{"url": {loc}}), 202)
	job, ok := app.scheduler.pop()
	if !ok || job.strictMetadata || len(p.Jobs) != 1 {
		t.Fatal("metadata privacy choice not admitted")
	}
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(p.Jobs[0]) != "complete" {
		t.Fatal("add failed")
	}
	ids, e := catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	if len(ids) != 1 {
		t.Fatal("unexpected subscription count")
	}
	id := ids[0]
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if folder != "the-podcast-workshop" {
		t.Fatal("readable folder was not selected")
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	mp3 := filepath.Join(media, folder, "2026-01-01-episode-1.mp3")
	tag, e := id3v2.Open(mp3, id3v2.Options{Parse: true})
	catMust(t, e)
	if tag.Album() != "The Podcast Workshop" || tag.Title() != "Episode 1" {
		t.Fatal("readable MP3 tags not written")
	}
	catMust(t, tag.Close())
	if _, e = os.Stat(filepath.Join(media, folder, coverFilename)); e != nil {
		t.Fatal("artwork missing")
	}
	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	s, e := summarizeCatalogue(ctx, r.catalogue, id, true)
	catMust(t, e)
	if !s.meta.descriptiveMetadata || podcastLabel(&s.meta) != "The Podcast Workshop" || len(s.rows) != 1 || s.rows[0].Title != "Episode 1" || s.archived != 1 {
		t.Fatal("readable labels not retained across restart or settings change")
	}
	other, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/other/podcast-workshop/feed.xml")
	catMust(t, e)
	otherFolder, e := catalogueFolder(ctx, r.catalogue, other)
	catMust(t, e)
	if !strings.HasPrefix(otherFolder, folder+"-") || otherFolder == folder {
		t.Fatal("collision-safe naming lost")
	}
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, other, "https://media.invalid/new-private-path"))
	m, e := loadCatalogueMeta(ctx, r.catalogue, other)
	catMust(t, e)
	if !m.descriptiveMetadata {
		t.Fatal("descriptive naming lost on source rotation")
	}
	got, e := catalogueFolder(ctx, r.catalogue, other)
	catMust(t, e)
	if got != otherFolder {
		t.Fatal("folder changed on source rotation")
	}
	app.Roots = r
	app.scheduler = newScheduler(ctx, app)
	p = inlineReply(t, inlinePost(h, "/podcasts/"+publicID(id)+"/delete", session, url.Values{"confirm": {"DELETE"}, "mode": {"retire-delete"}, "generation": {strconv.FormatUint(s.meta.Generation, 10)}, "owned": {"1"}}), 202)
	job, ok = app.scheduler.pop()
	if !ok {
		t.Fatal("delete not admitted")
	}
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(p.Jobs[0]) != "complete" {
		t.Fatal("confirmed deletion failed")
	}
	if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
		t.Fatal("deleted podcast directory remains", e)
	}
	catalogueCount(t, r.catalogue, "podcasts", 1)
	// The same feed can be deliberately subscribed in conservative mode.
	p = inlineReply(t, inlinePost(h, "/podcasts", session, url.Values{"url": {"https://media.invalid/strict/podcast-workshop/feed.xml"}, "strict_metadata": {"yes"}}), 202)
	job, ok = app.scheduler.pop()
	if !ok || !job.strictMetadata {
		t.Fatal("strict preference not admitted")
	}
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(p.Jobs[0]) != "complete" {
		t.Fatal("strict add failed")
	}
	ids, e = catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	for _, strictID := range ids {
		if strictID == other {
			continue
		}
		m, e := loadCatalogueMeta(ctx, r.catalogue, strictID)
		catMust(t, e)
		if m.descriptiveMetadata {
			t.Fatal("strict preference not persisted")
		}
		strictFolder, e := catalogueFolder(ctx, r.catalogue, strictID)
		catMust(t, e)
		if strictFolder != "podcast" {
			t.Fatal("strict path overlap not redacted")
		}
		catMust(t, editCatalogueMeta(ctx, r, strictID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
		catMust(t, rotateCatalogueSource(ctx, r.catalogue, strictID, "https://media.invalid/strict-new-source"))
		m, e = loadCatalogueMeta(ctx, r.catalogue, strictID)
		catMust(t, e)
		if m.descriptiveMetadata {
			t.Fatal("strict preference lost on source rotation")
		}
	}
	catalogueCount(t, r.catalogue, "podcasts", 2)
}

// Use a realistic large RSS window: the URL-shaped GUIDs are distinct from
// the media URLs and their opaque path components must still be protected.
func TestPremiumLongBacklog(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	var b strings.Builder
	b.WriteString(`<rss version="2.0"><channel><title>Readable Premium Archive</title><image><url>https://media.invalid/readable-premium-archive/cover.png?token=synthetic-cover-secret</url></image>`)
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&b, `<item><guid>https://publisher.invalid/podcasts/identifiers/opaque-%032x</guid><title>Episode %d</title><pubDate>%s</pubDate><enclosure url="https://media.invalid/readable-premium-archive/audio/episode-%d-long-descriptive-filename.mp3?episode=%d&amp;signature=synthetic-signature-%032x" length="1" type="audio/mpeg"/></item>`, i, i, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(time.RFC1123Z), i, i, i)
	}
	b.WriteString(`</channel></rss>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/readable-premium-archive/token/synthetic-premium-secret/feed.xml" {
			return syntheticResponse(req, []byte(b.String()), "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/readable-premium-archive/token/synthetic-premium-secret/feed.xml?auth=synthetic-feed-secret")
	catMust(t, e)
	catalogueCount(t, r.catalogue, "episodes", 1000)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if j.folder != "readable-premium-archive" || !j.meta.metadataClassified || episodeLabel(&j.meta, &j.ep) != "Episode 1" {
		t.Fatal("large premium backlog suppressed descriptive names")
	}
	for _, secret := range []string{"opaque-000000000000000000000000000003e8", "synthetic-premium-secret", "synthetic-feed-secret", "synthetic-cover-secret", "synthetic-signature-000000000000000000000000000003e8"} {
		if publicText(&j.meta, secret, "held") != "held" {
			t.Fatal("retained credential or opaque GUID not filtered")
		}
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	tag, e := id3v2.Open(filepath.Join(media, j.folder, "2026-01-01-episode-1.mp3"), id3v2.Options{Parse: true})
	catMust(t, e)
	defer tag.Close()
	if tag.Album() != "Readable Premium Archive" || tag.Title() != "Episode 1" {
		t.Fatal("large backlog MP3 tags suppressed")
	}
}

func TestPublicPathGUIDHistory(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	const mixed = "https://media.invalid/audio/token/synthetic-mixed-component"
	const conflict = "https://publisher.invalid/identifiers/token/synthetic-historical-component"
	item := func(guid, title, enclosure, day string) string {
		return `<item><guid>` + guid + `</guid><title>` + title + `</title><pubDate>` + day + `</pubDate><enclosure url="` + enclosure + `" length="1" type="audio/mpeg"/></item>`
	}
	wrap := func(items string) []byte {
		return []byte(`<rss version="2.0"><channel><title>Readable Archive</title>` + items + `</channel></rss>`)
	}
	first := item(mixed, "synthetic-mixed-component", mixed, "Thu, 01 Jan 2026 00:00:00 +0000")
	feed := wrap(first + item(conflict, "Conflict A", "https://media.invalid/audio/a", "Fri, 02 Jan 2026 00:00:00 +0000") + item(conflict, "Conflict B", "https://media.invalid/audio/b", "Fri, 02 Jan 2026 00:00:00 +0000"))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed.xml" {
			return syntheticResponse(req, feed, "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://media.invalid/feed.xml", false)
	catMust(t, e)
	check := func(day string) {
		t.Helper()
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		if !j.meta.metadataClassified || episodeLabel(&j.meta, &j.ep) != "Episode" {
			t.Fatal("GUID component was not redacted in complete context")
		}
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
		tag, e := id3v2.Open(filepath.Join(media, j.folder, day+"-episode.mp3"), id3v2.Options{Parse: true})
		catMust(t, e)
		defer tag.Close()
		if tag.Title() != "Episode" || tag.Album() != "Readable Archive" {
			t.Fatal("GUID component escaped into tags or unrelated title suppressed")
		}
	}
	check("2026-01-01")
	// The conflicting GUID is no longer in the accepted snapshot and never
	// had an episode row. Its immutable observation must preserve its role.
	feed = wrap(item("synthetic-next-guid", "synthetic-historical-component", "https://media.invalid/audio/new", "Sat, 03 Jan 2026 00:00:00 +0000"))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check("2026-01-03")
	s, e := summarizeCatalogue(ctx, r.catalogue, id, true)
	catMust(t, e)
	if len(s.rows) != 2 || s.rows[0].Title != "Episode" || s.rows[1].Title != "Episode" {
		t.Fatal("GUID component escaped into management labels")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET metadata_history_unknown=1 WHERE podcast_id=?`, id)
		return e
	}))
	s, e = summarizeCatalogue(ctx, r.catalogue, id, true)
	catMust(t, e)
	if s.meta.metadataClassified || podcastLabel(&s.meta) != "Podcast" {
		t.Fatal("unknown private history did not fail closed")
	}
}

func TestPublicPathRedactionBoundsAndURLForms(t *testing.T) {
	const raw = "https://example.invalid/public-name/feed.xml"
	m := &PodcastMeta{FeedURL: raw, Title: "Public Name", descriptiveMetadata: true}
	idx := &EpisodeIndex{Episodes: []EpisodeEntry{{EnclosureURL: raw, GUID: raw}}}
	m.descriptiveMetadata = false
	classifyMetadata(m, idx)
	if !m.metadataClassified || publicFolderName(m) != "podcast" {
		t.Fatal("strict mode lost unmarked GUID path protection")
	}
	m.descriptiveMetadata = true
	classifyMetadata(m, idx)
	if !m.metadataClassified || publicFolderName(m) != "public-name" {
		t.Fatal("ordinary mixed-role URL suppressed descriptive title")
	}
	for _, v := range []string{raw, url.QueryEscape(raw), url.PathEscape(raw), url.QueryEscape(url.QueryEscape(raw))} {
		if publicText(m, v, "held") != "held" {
			t.Fatal("complete URL escaped redaction")
		}
	}
	for i := 0; i <= maxDescriptiveSecrets; i++ {
		idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: fmt.Sprintf("opaque-%08x", i)})
	}
	classifyMetadata(m, idx)
	if m.metadataClassified || publicText(m, "Descriptive title", "held") != "held" {
		t.Fatal("protected-value overflow failed open")
	}
}

// The privacy check must see the exact native slug, including its final
// twenty bytes beyond the legacy 80-byte title limit.
func TestPremiumNormalizedLongFilenameCredential(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(strconv.FormatBool(strict), func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			raw, e := os.ReadFile("testdata/episode.mp3")
			catMust(t, e)
			title := strings.Repeat("a", 80) + " Synthetic Path"
			feed := []byte(`<rss version="2.0"><channel><title>Readable Archive</title><item><guid>synthetic-guid</guid><title>` + title + `</title><pubDate>Thu, 01 Jan 2026 00:00:00 +0000</pubDate><enclosure url="https://media.invalid/audio/1?token=synthetic-path" length="1" type="audio/mpeg"/></item></channel></rss>`)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/feed.xml" {
					return syntheticResponse(req, feed, "application/rss+xml"), nil
				}
				return syntheticResponse(req, raw, "audio/mpeg"), nil
			})
			id, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://media.invalid/feed.xml", strict)
			catMust(t, e)
			j, e := nextCatalogueJob(ctx, r.catalogue, id)
			catMust(t, e)
			if !j.meta.metadataClassified || episodeLabel(&j.meta, &j.ep) != title || publicText(&j.meta, "synthetic-path", "held") != "held" {
				t.Fatal("fixture did not isolate slug normalization")
			}
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			var name string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			if name != "2026-01-01-episode.mp3" {
				t.Fatal("normalized protected value in filename")
			}
			tag, e := id3v2.Open(filepath.Join(media, j.folder, name), id3v2.Options{Parse: true})
			catMust(t, e)
			defer tag.Close()
			if tag.Title() != title {
				t.Fatal("unrelated descriptive tag changed")
			}
		})
	}
}
