package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompanionOverflowWitnessHistory(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	const base = "https://example.invalid/feed"
	declaration := func(i int) companionDeclaration {
		return companionDeclaration{Kind: "transcript", URL: fmt.Sprintf("part-%d.txt", i), MIME: "text/plain"}
	}
	omitted := make([]string, maxCompanionOverflowEvidence)
	for i := range omitted {
		omitted[i] = companionFingerprint(declaration(i))
	}
	reconcile := func(base string, retained []companionDeclaration, omitted []string) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return reconcileCompanionOverflow(ctx, tx, testPodcastID, testEpisodeID, 0, base, retained, omitted, true)
		}))
	}
	reconcile(base, nil, omitted)
	reconcile(base, nil, []string{companionFingerprint(declaration(0)), companionFingerprint(declaration(len(omitted)))})
	// Withdrawal without a retained declaration cannot clear a witness.
	reconcile(base, nil, nil)
	catalogueCount(t, r.catalogue, "companion_overflow", len(omitted)+1)
	catalogueCount(t, r.catalogue, "companion_limits", 0)
	reconcile("https://example.invalid/another/feed", []companionDeclaration{declaration(0)}, nil)
	catalogueCount(t, r.catalogue, "companion_overflow", len(omitted)+1)
	reconcile(base, []companionDeclaration{declaration(0)}, nil)
	catalogueCount(t, r.catalogue, "companion_overflow", len(omitted))
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestNativeOPMLAdmittedAssembly(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	app := &App{Roots: r}
	// Isolated transport test; authentication/CSRF are exercised on both
	// actual export routes in the subscription registry regression.
	s := httptest.NewUnstartedServer(app.expensiveExport(func(w http.ResponseWriter, req *http.Request) {
		if _, ok := req.Context().Deadline(); ok {
			t.Error("export inherited fixed page deadline")
		}
		time.Sleep(500 * time.Millisecond)
		app.handleOPMLExport(w, req)
	}))
	s.Config.WriteTimeout = 250 * time.Millisecond
	s.StartTLS()
	defer s.Close()
	client := *s.Client()
	client.Timeout = 10 * time.Second
	resp, e := client.Post(s.URL+"/opml/export", "application/x-www-form-urlencoded", nil)
	catMust(t, e)
	b, e := io.ReadAll(resp.Body)
	resp.Body.Close()
	catMust(t, e)
	code, h := resp.StatusCode, resp.Header
	var doc OPML
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("export status %d", code)
	}
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Body.Outlines) != 1 || doc.Body.Outlines[0].XMLURL != "https://example.invalid/feed" {
		t.Fatal("complete export lost source")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := httptest.NewRecorder()
	app.expensiveExport(app.handleOPMLExport)(out, httptest.NewRequest("POST", "/opml/export", nil).WithContext(ctx))
	if out.Code < 400 || out.Header().Get("Content-Disposition") != "" || app.pageBusy.Load() {
		t.Fatal("cancelled export accepted or leaked admission")
	}
}

func TestPublisherChapterLocationProjection(t *testing.T) {
	p := &passthroughMetadata{ctx: context.Background(), meta: &PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"syntheticprivatevalue"}}}
	raw := []byte(`{"version":"1.2.0","podcastName":"Example","waypoints":true,"chapters":[{"startTime":0,"title":"Introduction","location":{"name":"Example City","geo":"geo:52.1,9.2;u=100","osm":"R123","extra":"https://tracking.example/a"}},{"startTime":1,"location":{"name":"syntheticprivatevalue","geo":"geo:52,9"}},{"startTime":2,"location":{"name":"Invalid","geo":"geo:91,9"}}]}`)
	doc, e := parsePodcastChapters(raw)
	catMust(t, e)
	rendered, e := chapterDocumentProjection(p, doc, raw)
	catMust(t, e)
	for _, want := range []string{`"podcastName":"Example"`, `"waypoints":true`, `"location":{"name":"Example City","geo":"geo:52.1,9.2;u=100","osm":"R123"}`} {
		if !strings.Contains(string(rendered), want) {
			t.Fatalf("missing %s: %s", want, rendered)
		}
	}
	for _, bad := range []string{"tracking.example", "syntheticprivatevalue", "geo:91"} {
		if strings.Contains(string(rendered), bad) {
			t.Fatal("unqualified location")
		}
	}
	source, e := readChapterDocument(raw)
	catMust(t, e)
	for i, v := range source.Chapters {
		_, ext, e := decodeProjectedChapter(p, v, -1)
		catMust(t, e)
		if (ext["location"] != nil) != (i == 0) {
			t.Fatal("streamed location differs", i)
		}
	}
	if qualifiedChapterExtension(p, "waypoints", json.RawMessage(`"true"`), true) != nil {
		t.Fatal("non-boolean waypoints")
	}
}

func TestRSSCaptionDeclarationFidelity(t *testing.T) {
	ctx := context.Background()
	const caption = `<podcast:transcript url="https://example.invalid/captions.vtt" type="text/vtt" language="en" rel="captions"/>`
	const ordinary = `<podcast:transcript url="https://example.invalid/captions.vtt" type="text/vtt" language="en"/>`
	r, media := companionPendingFixture(t, caption)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	text := []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nOrdinary words\n")
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, text, "text/vtt"), nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	var stable string
	var stablePath string
	check := func(want string) {
		t.Helper()
		code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if code != 200 {
			t.Fatal("feed", code)
		}
		var doc struct {
			Channel struct {
				Items []struct {
					Transcripts []rssAssetRef `xml:"https://podcastindex.org/namespace/1.0 transcript"`
				} `xml:"item"`
			} `xml:"channel"`
		}
		catMust(t, xml.Unmarshal(b, &doc))
		if len(doc.Channel.Items) != 1 || len(doc.Channel.Items[0].Transcripts) != 1 {
			t.Fatalf("missing transcript: %s", b)
		}
		tr := doc.Channel.Items[0].Transcripts[0]
		if tr.Relation != want || tr.MIME != "text/vtt" {
			t.Fatalf("role %q mime %q", tr.Relation, tr.MIME)
		}
		if stablePath != "" && stablePath != strings.TrimPrefix(tr.URL, g.server.URL) {
			t.Fatal("asset identity changed")
		}
		stable = tr.URL
		stablePath = strings.TrimPrefix(stable, g.server.URL)
	}
	refresh := func(decl string) {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + decl + `</item></channel></rss>`))
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), f))
	}
	check("captions")
	refresh(ordinary)
	check("")
	refresh(caption + ordinary)
	check("")
	refresh(caption)
	check("captions")
	catalogueCount(t, r.catalogue, "companion_caption_declarations", 1)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	// Ordinary and portable logical backups must both preserve explicit
	// publisher roles and stable asset identity while revoking credentials.
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		root := t.TempDir()
		restCfg := cfg
		restCfg.ConfigDir = privateTestDir(t, filepath.Join(root, "config"))
		restCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(root, "media"), restCfg.MediaPermissionProfile)
		catMust(t, restoreArchiveMode(ctx, restCfg, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, restCfg.ConfigDir, restCfg.MediaDir, false)
		catMust(t, e)
		catalogueCount(t, rest.catalogue, "companion_caption_declarations", 1)
		g = newRSSNativeTLS(t, rest)
		g.action(t, "/distribution", "enable", "", 303)
		g.action(t, path, "enable", "", 303)
		cred = g.action(t, path, "create", "", 200)
		check("captions")
		g.server.Close()
		g.delivery.stopAndWait()
		catMust(t, rest.Close())
	}
}

func TestNativeOPMLImmutableSnapshot(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	snapshot, e := captureCatalogueOPML(ctx, r.catalogue, "")
	catMust(t, e)
	defer snapshot.close()
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/rotated"))
	result, e := renderCatalogueOPML(ctx, r.catalogue, snapshot)
	catMust(t, e)
	defer result.close()
	rd, e := result.reader()
	catMust(t, e)
	b, e := io.ReadAll(rd)
	catMust(t, e)
	var doc OPML
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Body.Outlines) != 1 || doc.Body.Outlines[0].XMLURL != "https://example.invalid/feed" {
		t.Fatal("snapshot changed", doc.Body.Outlines)
	}
	b, e = buildCatalogueOPML(ctx, r.catalogue)
	catMust(t, e)
	doc = OPML{}
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Body.Outlines) != 1 || doc.Body.Outlines[0].XMLURL != "https://example.invalid/rotated" {
		t.Fatal("current export stale", doc.Body.Outlines)
	}
}
