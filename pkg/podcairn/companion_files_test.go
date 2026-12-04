package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFileBackedCompanionLifecycle(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain" language="en"/>`)
	config := anchorDir(r.config)
	config, e := os.Readlink(config)
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	line := []byte("Ordinary synthetic transcript. Café and other spoken words.\n")
	original := bytes.Repeat(line, int(maxCompanionBytes)/len(line)+20000)
	if !utf8.Valid(original) || int64(len(original)) <= maxCompanionBytes {
		t.Fatal("bad fixture")
	}
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	conditional := ""
	notModified := false
	unknownLength := true
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		if req.Header.Get("If-None-Match") != conditional {
			t.Fatal("bad validator")
		}
		resp := syntheticResponse(req, original, "text/plain")
		resp.Header.Set("ETag", `"large"`)
		if unknownLength {
			resp.ContentLength = -1
		}
		if notModified {
			resp.Body = io.NopCloser(bytes.NewReader(nil))
			resp.StatusCode = 304
			resp.ContentLength = 0
		}
		return resp, nil
	})
	acquire := func() {
		t.Helper()
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("no companion acquired")
		}
	}
	acquire()
	catalogueCount(t, r.catalogue, "companion_files", 1)
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	var id, hash string
	var size int64
	var storage string
	var bodyAbsent bool
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,f.size,a.storage_kind,a.body IS NULL FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id`).Scan(&id, &hash, &size, &storage, &bodyAbsent)
	}))
	if hash != catalogueDigest(original) || size != int64(len(original)) || storage != "file" || !bodyAbsent {
		t.Fatal("incorrect baseline or BLOB allocation")
	}
	name := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
	got, e := os.ReadFile(name)
	catMust(t, e)
	if !bytes.Equal(got, original) {
		t.Fatal("streamed bytes differ")
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	report, e := verifyPodcast(ctx, r, testPodcastID, "")
	catMust(t, e)
	if report.CompanionsObserved != 1 || report.CompanionsDamaged != 0 {
		t.Fatal(report)
	}
	forceDue := func() {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
			return e
		}))
	}
	forceDue()
	notModified = true
	conditional = `"large"`
	acquire()
	catalogueCount(t, r.catalogue, "companion_files", 1)
	// Repeated identical positive response reuses the already owned file.
	forceDue()
	notModified = false
	unknownLength = false
	acquire()
	catalogueCount(t, r.catalogue, "companion_files", 1)
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	assertFeed := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			code, _, body := rssProofExchange(t, g, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil)
			if code == 200 {
				if bytes.Contains(body, []byte("/asset/"+id+"\"")) != want {
					t.Fatalf("feed want %t: %.1000s", want, body)
				}
				return
			}
			if code != 503 || time.Now().After(deadline) {
				t.Fatalf("feed %d, want %t: %.1000s", code, want, body)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	assertFeed(true)
	route := "/archive/" + testPodcastID + "/asset/" + id
	code, _, body := g.exchange(t, "GET", route, cred, http.Header{"Range": {"bytes=101-300"}}, nil)
	if code != 206 || !bytes.Equal(body, original[101:301]) {
		t.Fatal("large asset range", code)
	}
	req, e := http.NewRequest("GET", g.server.URL+route, nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	res, e := g.server.Client().Do(req)
	catMust(t, e)
	body, e = io.ReadAll(io.LimitReader(res.Body, int64(len(original))+1))
	catMust(t, e)
	catMust(t, res.Body.Close())
	if res.StatusCode != 200 || !bytes.Equal(body, original) {
		t.Fatal("large asset delivery", res.StatusCode, len(body))
	}
	urlGrant := issueURLGrant(t, g, testPodcastID, "")
	urlRoute := rssURLPath(urlGrant, testPodcastID, "/asset/"+id)
	urlCode, urlHeader, urlRange := fetchURLResource(t, g, urlRoute, http.Header{"Range": {"bytes=101-300"}})
	if urlCode != 206 || !bytes.Equal(urlRange, original[101:301]) {
		t.Fatal("private URL large asset range", urlCode)
	}
	requireURLPrivate(t, urlHeader)
	urlCode, urlHeader, urlBody := fetchLargeURLResource(t, g, urlRoute, int64(len(original))+1)
	if urlCode != 200 || !bytes.Equal(urlBody, original) {
		t.Fatal("private URL large asset delivery", urlCode)
	}
	requireURLPrivate(t, urlHeader)
	if denied, _, _ := fetchURLResource(t, g, route, nil); denied != 401 {
		t.Fatal("unauthenticated large transcript", denied)
	}
	// Permission changes also invalidate cached disclosure evidence, without
	// requiring any change to the original bytes.
	catMust(t, os.Chmod(name, 0640))
	assertFeed(false)
	if denied, _, _ := g.exchange(t, "GET", route, cred, nil, nil); denied != 404 {
		t.Fatal("companion with unsafe permissions served", denied)
	}
	if denied, _, _ := fetchURLResource(t, g, urlRoute, nil); denied != 404 {
		t.Fatal("companion with unsafe permissions served via URL", denied)
	}
	catMust(t, os.Chmod(name, privateFileMode))
	assertFeed(true)
	// A mutation invalidates both cached feed qualification and direct serving
	// before a scheduled verification has recorded damage.
	f, e := os.OpenFile(name, os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.WriteAt([]byte("X"), 0)
	catMust(t, e)
	catMust(t, f.Close())
	assertFeed(false)
	st, _, e := verifyCompanion(ctx, r, testPodcastID, id, verificationPassBytes)
	catMust(t, e)
	if st != "mismatch" {
		t.Fatal(st)
	}
	code, _, _ = g.exchange(t, "GET", route, cred, nil, nil)
	if code != 404 {
		t.Fatal("damaged asset served", code)
	}
	if code, _, _ := fetchURLResource(t, g, urlRoute, nil); code != 404 {
		t.Fatal("damaged asset served via private URL", code)
	}
	catMust(t, os.WriteFile(name, original, privateFileMode))
	st, _, e = verifyCompanion(ctx, r, testPodcastID, id, verificationPassBytes)
	catMust(t, e)
	if st != "verified" {
		t.Fatal(st)
	}
	assertFeed(true)
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		b, e := os.ReadFile(filepath.Join(target.MediaDir, archivePrivate, protectedFolder(testPodcastID), companionFilename(id)))
		catMust(t, e)
		if !bytes.Equal(b, original) {
			t.Fatal("restore lost bytes")
		}
		st, _, e := verifyCompanion(ctx, rest, testPodcastID, id, verificationPassBytes)
		catMust(t, e)
		if st != "verified" {
			t.Fatal(st)
		}
		m, e := loadCatalogueMeta(ctx, rest.catalogue, testPodcastID)
		catMust(t, e)
		if e = beginConfirmedDeletion(ctx, rest, testPodcastID, m.Generation, 1, true); !errors.Is(e, errSettings) {
			t.Fatal("stale count deletion allowed", e)
		}
		catMust(t, beginConfirmedDeletion(ctx, rest, testPodcastID, m.Generation, 1, true, 1))
		done, e := processDeletion(ctx, rest, testPodcastID, nil)
		catMust(t, e)
		if !done {
			t.Fatal("deletion incomplete")
		}
		catalogueCount(t, rest.catalogue, "companion_files", 0)
		if _, e = os.Stat(filepath.Join(target.MediaDir, archivePrivate, protectedFolder(testPodcastID))); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("private folder not removed", e)
		}
		catMust(t, rest.Close())
	}
}

func largeCompanionFixture() []byte {
	line := []byte("Synthetic publisher transcript for interruption tests.\n")
	return bytes.Repeat(line, int(maxCompanionBytes)/len(line)+1)
}

func runCompanionBoundary(t *testing.T, r *archiveRoots, fault acquisitionFault) error {
	t.Helper()
	return runCompanionBoundaryBody(t, r, largeCompanionFixture(), fault)
}

func runCompanionBoundaryBody(t *testing.T, r *archiveRoots, b []byte, fault acquisitionFault) error {
	t.Helper()
	return runCompanionBoundaryBodyContext(context.Background(), t, r, b, fault)
}

func runCompanionBoundaryBodyContext(ctx context.Context, t *testing.T, r *archiveRoots, b []byte, fault acquisitionFault) error {
	t.Helper()
	var a companionAsset
	a.podcast = testPodcastID
	var p feedControl
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		p, e = loadFeedControl(ctx, q, a.podcast)
		if e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT declaration_id,coalesce(episode_id,''),kind,locator,mime,language,coalesce(parent_id,''),source_generation,generation,coalesce(current_id,'') FROM companion_declarations WHERE podcast_id=? LIMIT 1`, a.podcast).Scan(&a.id, &a.episode, &a.kind, &a.locator, &a.mime, &a.language, &a.parent, &a.source, &a.generation, &a.current)
	}))
	return retainCompanionFile(ctx, r, a, p, a.locator, bytes.NewReader(b), int64(len(b)), nil, FeedValidators{}, fault)
}

func TestCompanionFileKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_COMPANION") != "1" {
		return
	}
	r, e := acquireArchiveRoots(context.Background(), os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	defer r.Close()
	e = runCompanionBoundary(t, r, func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatal("kill point not reached", e)
}

func TestCompanionFileIntentRecovery(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"companion-intent", "companion-created", "companion-identified", "companion-staged", "companion-prepared", "companion-published", "companion-committed"} {
		t.Run(step, func(t *testing.T) {
			r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
			config, e := os.Readlink(anchorDir(r.config))
			catMust(t, e)
			catMust(t, r.Close())
			cmd := exec.Command(os.Args[0], "-test.run=^TestCompanionFileKillHelper$")
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_COMPANION=1", "PODCAIRN_TEST_CONFIG="+config, "PODCAIRN_TEST_MEDIA="+media, "PODCAIRN_TEST_STEP="+step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v %s", e, out)
			}
			for range 2 {
				r, e = acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				switch step {
				case "companion-created":
					catalogueCount(t, r.catalogue, "companion_files", 0)
					v, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
					catMust(t, e)
					if v.stageID.inode != "" {
						t.Fatal("invented physical identity")
					}
					f, e := inspectIntentFile(r.staging, v.stage)
					catMust(t, e)
					if f == nil || f.size != 0 {
						t.Fatal("unknown file lost or modified")
					}
					f.close()
				case "companion-intent", "companion-identified", "companion-staged":
					catalogueCount(t, r.catalogue, "companion_file_intents", 0)
					catalogueCount(t, r.catalogue, "companion_files", 0)
				default:
					catalogueCount(t, r.catalogue, "companion_file_intents", 0)
					catalogueCount(t, r.catalogue, "companion_files", 1)
					var id string
					catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
						return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&id)
					}))
					repairBytes(t, filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id)), largeCompanionFixture())
				}
				catMust(t, r.Close())
			}
		})
	}
}

func TestCompanionFileNoClobber(t *testing.T) {
	t.Run("large", func(t *testing.T) { testCompanionFileNoClobber(t, largeCompanionFixture()) })
	t.Run("small", func(t *testing.T) { testCompanionFileNoClobber(t, []byte("Small synthetic transcript.")) })
}

func testCompanionFileNoClobber(t *testing.T, original []byte) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	interrupted := errors.New("synthetic interruption")
	e := runCompanionBoundaryBody(t, r, original, func(s string) error {
		if s == "companion-prepared" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	v, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	path := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(v.asset))
	// Same bytes alone do not authorize adopting an unknown destination.
	catMust(t, os.WriteFile(path, original, privateFileMode))
	before, e := os.Stat(path)
	catMust(t, e)
	if e = finishCompanionFile(ctx, r, testPodcastID, nil); e == nil {
		t.Fatal("unknown original adopted")
	}
	catalogueCount(t, r.catalogue, "companion_files", 0)
	catalogueCount(t, r.catalogue, "companion_file_intents", 1)
	after, e := os.Stat(path)
	catMust(t, e)
	if !os.SameFile(before, after) {
		t.Fatal("unknown original replaced")
	}
	repairBytes(t, path, original)
	repairBytes(t, filepath.Join(media, archivePrivate, archiveStaging, v.stage), original)
	catMust(t, os.Remove(path))
	catMust(t, finishCompanionFile(ctx, r, testPodcastID, nil))
	catalogueCount(t, r.catalogue, "companion_files", 1)
	// A second exact transfer may remove its own scratch only while the
	// previously owned original is still present and verified.
	e = runCompanionBoundaryBody(t, r, original, func(s string) error {
		if s == "companion-committed" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	v, e = loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if v.phase != "duplicate_cleanup" {
		t.Fatal(v.phase)
	}
	catMust(t, os.Remove(path))
	if e = finishCompanionFile(ctx, r, testPodcastID, nil); e == nil {
		t.Fatal("last copy discarded")
	}
	repairBytes(t, filepath.Join(media, archivePrivate, archiveStaging, v.stage), original)
	catMust(t, os.WriteFile(path, original, privateFileMode))
	catMust(t, finishCompanionFile(ctx, r, testPodcastID, nil))
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
}

func TestLargeCompanionArtworkAndChapters(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:chapters url="https://example.invalid/chapters.json" type="application/json+chapters"/>`)
	var chapter bytes.Buffer
	chapter.WriteString(`{"version":"1.2.0","author":"File Publisher","chapters":[`)
	note := strings.Repeat("a", 4096)
	for i := range 2700 {
		if i > 0 {
			chapter.WriteByte(',')
		}
		fmt.Fprintf(&chapter, `{"startTime":%d,"title":"Chapter","description":%q`, i, note)
		if i == 2699 {
			chapter.WriteString(`,"img":"image.png","url":"https://example.invalid/info?token=synthetic-secret","group":"Final section","tags":["Conclusion"],"privateExtension":"https://tracking.example/resource"`)
		}
		chapter.WriteByte('}')
	}
	chapter.WriteString(`]}`)
	if int64(chapter.Len()) <= maxCompanionBytes || !json.Valid(chapter.Bytes()) {
		t.Fatal("bad chapter fixture")
	}
	var pngData bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 2048, 2048))
	// Incompressible encoding is not required: PNG's valid no-compression
	// mode exercises the real decoded image without fabricated payload bytes.
	for i := 3; i < len(im.Pix); i += 4 {
		im.Pix[i] = 255
	}
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	catMust(t, enc.Encode(&pngData, im))
	if int64(pngData.Len()) <= maxCompanionBytes {
		t.Fatal("bad image fixture")
	}
	pngPath := filepath.Join(t.TempDir(), "image.png")
	catMust(t, os.WriteFile(pngPath, pngData.Bytes(), 0600))
	mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", pngPath, "-f", "null", "-")
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/chapters.json":
			return syntheticResponse(req, chapter.Bytes(), "application/json"), nil
		case "/image.png":
			return syntheticResponse(req, pngData.Bytes(), "image/png"), nil
		case "/audio.mp3":
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		default:
			return nil, errors.New("unexpected synthetic request")
		}
	})
	for range 2 {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("expected companion")
		}
	}
	catalogueCount(t, r.catalogue, "companion_files", 2)
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	var chaptersID, imageID string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT asset_id FROM companion_assets WHERE kind='chapters' AND state='retained'`).Scan(&chaptersID); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_assets WHERE kind='chapter-art' AND parent_id=? AND state='retained'`, chaptersID).Scan(&imageID)
	}))
	folder := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID))
	repairBytes(t, filepath.Join(folder, companionFilename(chaptersID)), chapter.Bytes())
	repairBytes(t, filepath.Join(folder, companionFilename(imageID)), pngData.Bytes())
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	// The complete projected chapter timeline and its independently qualified
	// child are delivered without exposing private publisher fields.
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+imageID, cred, nil, nil)
	if code != 200 {
		t.Fatal("derivative denied", code)
	}
	_, kind, e := image.Decode(bytes.NewReader(body))
	catMust(t, e)
	if kind != "jpeg" {
		t.Fatal("raw original served")
	}
	route := "/archive/" + testPodcastID + "/asset/" + chaptersID
	deadline := time.Now().Add(time.Minute)
	for {
		code, _, body = rssProofExchange(t, g, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil)
		if code == 200 {
			if !bytes.Contains(body, []byte("/asset/"+chaptersID+`"`)) {
				t.Fatal("qualified chapter reference omitted")
			}
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatal("chapter feed", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	req, e := http.NewRequest("GET", g.server.URL+route, nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	res, e := g.server.Client().Do(req)
	catMust(t, e)
	projected, e := io.ReadAll(io.LimitReader(res.Body, int64(chapter.Len())+1<<20))
	catMust(t, e)
	catMust(t, res.Body.Close())
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json+chapters" || bytes.Contains(projected, []byte("synthetic-secret")) || res.Header.Get("ETag") != `"`+catalogueDigest(projected)+`"` {
		t.Fatal("chapter projection", res.StatusCode)
	}
	for _, want := range []string{`"author":"File Publisher"`, `"group":"Final section"`, `"tags":["Conclusion"]`} {
		if !bytes.Contains(projected, []byte(want)) {
			t.Fatalf("missing file-backed chapter field %s", want)
		}
	}
	if bytes.Contains(projected, []byte("tracking.example")) {
		t.Fatal("unsafe file-backed extension exposed")
	}
	var doc podcastChapters
	catMust(t, json.Unmarshal(projected, &doc))
	if doc.Version != "1.2.0" || len(doc.Chapters) != 2700 {
		t.Fatal("timeline truncated")
	}
	for i, ch := range doc.Chapters {
		if ch.Start != float64(i) || ch.Title != "Chapter" || ch.Description != note || ch.URL != "" {
			t.Fatal("changed chapter", i)
		}
	}
	if doc.Chapters[2699].Image != g.server.URL+"/archive/"+testPodcastID+"/asset/"+imageID {
		t.Fatal("missing local chapter image")
	}
	urlGrant := issueURLGrant(t, g, testPodcastID, "")
	urlRoute := rssURLPath(urlGrant, testPodcastID, "/asset/"+chaptersID)
	urlCode, urlHeader, urlProjection := fetchLargeURLResource(t, g, urlRoute, int64(chapter.Len())+1<<20)
	basicBase := g.server.URL + "/archive/" + testPodcastID
	urlBase := urlGrant.base(g.server.URL, testPodcastID)
	if urlCode != 200 || !bytes.Equal(bytes.ReplaceAll(urlProjection, []byte(urlBase), []byte(basicBase)), projected) || urlHeader.Get("ETag") != `"`+catalogueDigest(urlProjection)+`"` || urlHeader.Get("ETag") == res.Header.Get("ETag") {
		t.Fatal("private URL file-backed chapter projection", urlCode)
	}
	requireURLPrivate(t, urlHeader)
	for _, resource := range []string{route, "/archive/" + testPodcastID + "/asset/" + imageID} {
		if denied, _, _ := fetchURLResource(t, g, resource, nil); denied != 401 {
			t.Fatal("unauthenticated large chapter resource", denied)
		}
	}
	catMust(t, json.Unmarshal(urlProjection, &doc))
	if doc.Chapters[2699].Image != urlBase+"/asset/"+imageID {
		t.Fatal("private URL child image not rewritten")
	}
	urlCode, urlHeader, urlImage := fetchURLResource(t, g, rssURLPath(urlGrant, testPodcastID, "/asset/"+imageID), nil)
	basicCode, _, basicImage := rssProofExchange(t, g, "GET", "/archive/"+testPodcastID+"/asset/"+imageID, cred, nil)
	if urlCode != 200 || basicCode != 200 || !bytes.Equal(urlImage, basicImage) {
		t.Fatal("private URL chapter child image", urlCode, basicCode)
	}
	requireURLPrivate(t, urlHeader)
	urlCode, _, urlFeed := fetchURLResource(t, g, rssURLPath(urlGrant, testPodcastID, "/feed.xml"), nil)
	if urlCode != 200 || !bytes.Contains(urlFeed, []byte(urlBase+"/asset/"+chaptersID)) {
		t.Fatal("private URL large chapter feed", urlCode)
	}
	repairBytes(t, filepath.Join(folder, companionFilename(chaptersID)), chapter.Bytes())
	repairBytes(t, filepath.Join(folder, companionFilename(imageID)), pngData.Bytes())
}

func TestLargeCompanionPrivacyWindow(t *testing.T) {
	ctx := context.Background()
	for _, secret := range []string{"boundary-private-value", "https://example.invalid/secret", "%73ecret"} {
		t.Run(secret, func(t *testing.T) {
			meta := &PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"boundary-private-value"}}
			overlap := 4*len(meta.privateMetadata[0]) + 64
			window := overlap + 64<<10
			f, e := os.CreateTemp(t.TempDir(), "text-")
			catMust(t, e)
			defer f.Close()
			payload := strings.Repeat("a", window-3) + secret + strings.Repeat("b", window)
			_, e = f.WriteString(payload)
			catMust(t, e)
			if e = qualifyLargePlainText(ctx, &intentFile{file: f, size: int64(len(payload))}, meta); e == nil {
				t.Fatal("split unsafe text qualified")
			}
		})
	}
}

func TestCompanionCancellationDuringScratchOwnership(t *testing.T) {
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e = runCompanionBoundaryBodyContext(ctx, t, r, []byte("Small synthetic transcript."), func(step string) error {
		if step == "companion-created" {
			cancel()
		}
		return nil
	})
	if !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	v, e := loadCompanionFileIntent(context.Background(), r.catalogue, testPodcastID)
	catMust(t, e)
	f, e := inspectIntentFile(r.staging, v.stage)
	catMust(t, e)
	if !f.matches(v.stageID) || f.size != 0 {
		f.close()
		t.Fatal("cancelled creation lost ownership or wrote bytes")
	}
	f.close()
	catMust(t, r.Close())
	rest, e := acquireArchiveRoots(context.Background(), config, media, false)
	catMust(t, e)
	defer rest.Close()
	catMust(t, recoverAcquisitions(context.Background(), rest))
	catalogueCount(t, rest.catalogue, "companion_file_intents", 0)
	catalogueCount(t, rest.catalogue, "companion_files", 0)
	catalogueCount(t, rest.catalogue, "staging_holds", 0)
}

// A small original should have the same disclosure policy as an inline
// original, irrespective of how its bytes are retained.
func TestSmallCompanionFilePresentation(t *testing.T) {
	for _, tc := range []struct {
		name, declaration, original, mime, want, absent string
		denied                                          bool
	}{
		{"encoded", `<podcast:transcript url="https://example.invalid/transcript" type="text/plain; charset=iso-8859-1"/>`, "Caf\xe9 and ordinary speech.", "text/plain; charset=utf-8", "Café and ordinary speech.", "", false},
		{"generic", `<podcast:transcript url="https://example.invalid/transcript" type="application/octet-stream"/>`, "Ordinary synthetic speech.", "text/plain; charset=utf-8", "Ordinary synthetic speech.", "", false},
		{"html", `<podcast:transcript url="https://example.invalid/transcript" type="text/html"/>`, `<p>Ordinary speech.</p>`, "text/plain; charset=utf-8", "Ordinary speech.", "<p>", false},
		{"subtitle", `<podcast:transcript url="https://example.invalid/transcript" type="text/vtt"/>`, "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nOrdinary speech.\n", "text/vtt", "Ordinary speech.", "", false},
		{"json", `<podcast:transcript url="https://example.invalid/transcript" type="application/json"/>`, `{"version":"1.0.0","segments":[{"startTime":0,"endTime":1,"body":"Ordinary speech.","extension":"private unused field"}]}`, "application/json", "Ordinary speech.", "private unused field", false},
		{"chapters", `<podcast:chapters url="https://example.invalid/chapters" type="application/json+chapters"/>`, `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Introduction","privateExtension":"https://tracking.example/resource"}]}`, "application/json+chapters", "Introduction", "tracking.example", false},
		{"private", `<podcast:transcript url="https://example.invalid/transcript" type="text/plain"/>`, "Private https://example.invalid/transcript", "", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, media := companionPendingFixture(t, tc.declaration)
			catMust(t, runCompanionBoundaryBody(t, r, []byte(tc.original), nil))
			var id string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&id)
			}))
			name := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
			repairBytes(t, name, []byte(tc.original))
			audio, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, audio, "audio/mpeg"), nil
			})
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			route := "/archive/" + testPodcastID + "/asset/" + id
			code, header, body := g.exchange(t, "GET", route, cred, nil, nil)
			if tc.denied {
				if code != 404 {
					t.Fatal("private original disclosed", code)
				}
				return
			}
			if code != 200 || header.Get("Content-Type") != tc.mime || !bytes.Contains(body, []byte(tc.want)) || tc.absent != "" && bytes.Contains(body, []byte(tc.absent)) {
				t.Fatalf("presentation %d %q %q", code, header.Get("Content-Type"), body)
			}
			if header.Get("ETag") != `"`+catalogueDigest(body)+`"` {
				t.Fatal("invalid projection ETag")
			}
			code, _, ranged := g.exchange(t, "GET", route, cred, http.Header{"Range": {"bytes=0-3"}}, nil)
			if code != 206 || !bytes.Equal(ranged, body[:4]) {
				t.Fatal("projection range", code)
			}
			repairBytes(t, name, []byte(tc.original))
		})
	}
}

func testCompanionPath(t *testing.T, r *archiveRoots, id string) string {
	t.Helper()
	media, e := os.Readlink(anchorDir(r.media))
	catMust(t, e)
	return filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
}

func testCompanionOriginal(t *testing.T, r *archiveRoots, id string) []byte {
	t.Helper()
	b, e := os.ReadFile(testCompanionPath(t, r, id))
	catMust(t, e)
	return b
}

func testFileCompanionContent(ctx context.Context, r *archiveRoots, id string) ([]byte, string, error) {
	v, e := openCompanionFilePresentation(ctx, r, testPodcastID, id, nil)
	if e != nil {
		return nil, "", e
	}
	defer v.f.close()
	d := newRSSDelivery(ctx, r, "https://example.invalid")
	defer d.stopAndWait()
	return d.qualifyCompanionFile(ctx, v, nil, "https://example.invalid/archive")
}
