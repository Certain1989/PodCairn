package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// versionFixture serves whatever body is current for every address and fetches
// all extras that are due.
type versionFixture struct {
	r      *archiveRoots
	media  string
	body   func(path string) string
	client HTTPClient
}

func newVersionFixture(t *testing.T, item string) *versionFixture {
	r, media := companionPendingFixture(t, item)
	f := &versionFixture{r: r, media: media}
	f.client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(f.body(req.URL.Path)), "application/octet-stream"), nil
	})
	return f
}

func (f *versionFixture) fetch(t *testing.T) {
	t.Helper()
	catMust(t, f.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
		return e
	}))
	for range 20 {
		done, e := acquireCompanion(t.Context(), f.r, f.client, testPodcastID, newPassBudget())
		catMust(t, e)
		if done {
			return
		}
	}
	t.Fatal("extras stay due")
}

func (f *versionFixture) accept(t *testing.T, item string) {
	t.Helper()
	m, e := loadCatalogueMeta(t.Context(), f.r.catalogue, testPodcastID)
	catMust(t, e)
	feed, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + item + `</item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(t.Context(), f.r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), feed))
}

func (f *versionFixture) strings(t *testing.T, query string, args ...any) (out []string) {
	t.Helper()
	catMust(t, f.r.catalogue.read(t.Context(), func(q *sql.Conn) (e error) {
		out, e = companionIDs(t.Context(), q, query, args...)
		return e
	}))
	return out
}

// kept returns the contents of the stored files of a kind, the oldest first,
// and proves that the folder holds exactly the recorded files.
func (f *versionFixture) kept(t *testing.T, kind string) (out []string) {
	t.Helper()
	for _, id := range f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind=? AND state='retained' ORDER BY rowid`, kind) {
		out = append(out, string(testCompanionOriginal(t, f.r, id)))
	}
	catMust(t, f.r.catalogue.fullIntegrity(t.Context()))
	var names []string
	for _, id := range f.strings(t, `SELECT asset_id FROM companion_files ORDER BY asset_id`) {
		names = append(names, companionFilename(id))
	}
	if len(names) > 0 {
		var found []string
		entries, e := os.ReadDir(filepath.Dir(testCompanionPath(t, f.r, "")))
		catMust(t, e)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "companion-") {
				found = append(found, entry.Name())
			}
		}
		if !slices.Equal(names, found) {
			t.Fatalf("recorded %v, stored %v", names, found)
		}
	}
	if left := f.strings(t, `SELECT asset_id FROM companion_removals`); len(left) > 0 {
		t.Fatal("unfinished removals", left)
	}
	return out
}

const versionTranscript = `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`

func TestCompanionVersionsLimited(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newest int // negative: nothing saved
		served string
		want   string
	}{
		{"unchanged", -1, "1111", "1"},
		{"up to the limit", -1, "1234", "1 2 3 4"},
		{"first and newest three", -1, "123456", "1 4 5 6"},
		{"saved number", 1, "12345", "1 5"},
		{"all", 0, "123456", "1 2 3 4 5 6"},
		{"returned to the first", 1, "1231", "1 3"},
		{"returned to an older one", 2, "12343", "1 3 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVersionFixture(t, versionTranscript)
			if tc.newest >= 0 {
				catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, tc.newest))
			}
			for _, version := range tc.served {
				f.body = func(string) string { return string(version) }
				f.fetch(t)
			}
			if got := strings.Join(f.kept(t, "transcript"), " "); got != tc.want {
				t.Fatalf("kept %s, want %s", got, tc.want)
			}
			current := f.strings(t, `SELECT current_id FROM companion_declarations`)
			if got := string(testCompanionOriginal(t, f.r, current[0])); got != tc.served[len(tc.served)-1:] {
				t.Fatal("wrong current version", got)
			}
		})
	}
}

// The same bytes can belong to two addresses with different histories.
func TestCompanionVersionsShared(t *testing.T) {
	f := newVersionFixture(t, versionTranscript+`<podcast:transcript url="https://example.invalid/copy.txt" type="text/plain"/>`)
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 1))
	for _, step := range []struct{ one, two string }{{"1", "1"}, {"2", "1"}, {"3", "2"}, {"4", "2"}, {"5", "2"}} {
		f.body = func(path string) string {
			if path == "/copy.txt" {
				return step.two
			}
			return step.one
		}
		f.fetch(t)
	}
	if got := strings.Join(f.kept(t, "transcript"), " "); got != "1 2 5" {
		t.Fatal("kept", got)
	}
}

func versionPicture(version string) string {
	img := image.NewGray(image.Rect(0, 0, 1, 1))
	img.Pix[0] = version[0]
	var out bytes.Buffer
	if e := png.Encode(&out, img); e != nil {
		panic(e)
	}
	return out.String()
}

func versionPictures(versions ...string) (out []string) {
	for _, v := range versions {
		out = append(out, versionPicture(v))
	}
	return out
}

func versionChapters(version string) func(string) string {
	return func(path string) string {
		if strings.HasSuffix(path, ".json") {
			return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter ` + version + `","img":"https://example.invalid/picture-` + version + `"}]}`
		}
		return versionPicture(strings.TrimPrefix(path, "/picture-"))
	}
}

const versionChaptersItem = `<podcast:chapters url="https://example.invalid/chapters.json" type="application/json+chapters"/>`

// The pictures of a chapter file are stored for that version of it alone.
func TestCompanionVersionsWithPictures(t *testing.T) {
	f := newVersionFixture(t, versionChaptersItem)
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 2))
	for i := range 5 {
		f.body = versionChapters(fmt.Sprint(i + 1))
		f.fetch(t)
	}
	if got := f.kept(t, "chapters"); len(got) != 3 || !strings.Contains(got[0], "Chapter 1") || !strings.Contains(got[1], "Chapter 4") || !strings.Contains(got[2], "Chapter 5") {
		t.Fatal("kept", got)
	}
	if got := f.kept(t, "chapter-art"); !slices.Equal(got, versionPictures("1", "4", "5")) {
		t.Fatal("kept", got)
	}
}

func TestCompanionVersionsInFeed(t *testing.T) {
	item := func(version string) string {
		return `<description>Notes ` + version + `</description><psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00" title="Chapter ` + version + `" image="https://example.invalid/picture-` + version + `"/></psc:chapters>`
	}
	f := newVersionFixture(t, item("1"))
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 2))
	for i := range 5 {
		version := fmt.Sprint(i + 1)
		f.body = versionChapters(version)
		f.accept(t, item(version))
		f.fetch(t)
	}
	if got := f.kept(t, "chapter-art"); !slices.Equal(got, versionPictures("1", "4", "5")) {
		t.Fatal("kept", got)
	}
	for _, kind := range []string{"notes", "chapters"} {
		got := f.strings(t, `SELECT CAST(body AS TEXT) FROM companion_assets WHERE kind=? AND storage_kind='inline' AND body NOT LIKE '{"item"%' AND `+companionRoleSQL("companion_assets")+`!='metadata' ORDER BY rowid`, kind)
		if len(got) != 3 || !strings.Contains(got[0], " 1") || !strings.Contains(got[1], " 4") || !strings.Contains(got[2], " 5") {
			t.Fatal("kept", kind, got)
		}
	}
}

// An interrupted removal is completed later and never touches another file.
func TestCompanionVersionsInterrupted(t *testing.T) {
	stop := errors.New("interrupted")
	for _, point := range []string{"recording-journaled", "recording-unlinked"} {
		for nth := range 2 {
			t.Run(fmt.Sprint(point, nth), func(t *testing.T) {
				f := newVersionFixture(t, versionChaptersItem)
				catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 0))
				for i := range 4 {
					f.body = versionChapters(fmt.Sprint(i + 1))
					f.fetch(t)
				}
				catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 2))
				declaration := f.strings(t, `SELECT declaration_id FROM companion_declarations WHERE kind='chapters'`)[0]
				seen := 0
				if e := trimCompanionVersions(t.Context(), f.r, testPodcastID, declaration, func(at string) error {
					if at == point {
						if seen++; seen > nth {
							return stop
						}
					}
					return nil
				}); !errors.Is(e, stop) {
					t.Fatal("not interrupted", e)
				}
				catMust(t, f.r.catalogue.fullIntegrity(t.Context()))
				catMust(t, recoverRecordingRemovals(t.Context(), f.r))
				if got := f.kept(t, "chapter-art"); !slices.Equal(got, versionPictures("1", "3", "4")) {
					t.Fatal("kept", got)
				}
				if got := f.kept(t, "chapters"); len(got) != 3 || strings.Contains(strings.Join(got, ""), "Chapter 2") {
					t.Fatal("kept", got)
				}
			})
		}
	}
}

// Unexpected bytes under a recorded name are evidence, not a surplus version.
func TestCompanionVersionsDamagedStay(t *testing.T) {
	f := newVersionFixture(t, versionTranscript)
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 1))
	for _, version := range []string{"1", "2"} {
		f.body = func(string) string { return version }
		f.fetch(t)
	}
	id := f.strings(t, `SELECT current_id FROM companion_declarations`)[0]
	catMust(t, os.WriteFile(testCompanionPath(t, f.r, id), []byte("x"), 0600))
	f.body = func(string) string { return "3" }
	f.fetch(t)
	if got := strings.Join(f.kept(t, "transcript"), " "); got != "1 x 3" {
		t.Fatal("kept", got)
	}
}

func TestVersionLimitSetting(t *testing.T) {
	app := browserDocumentApp(t)
	roots := app.Roots
	record, e := roots.settings.read(t.Context())
	catMust(t, e)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	read := func() (n int) {
		catMust(t, roots.catalogue.read(context.Background(), func(q *sql.Conn) (e error) {
			n, e = readCompanionVersionPolicy(t.Context(), q)
			return e
		}))
		return n
	}
	for _, tc := range []struct {
		keep, newest string
		status, want int
	}{
		{"newest", "7", 303, 7},
		{"newest", "0", 400, 7},
		{"newest", "1001", 400, 7},
		{"newest", "many", 400, 7},
		{"other", "5", 400, 7},
		{"all", "3", 303, 0},
		{"newest", "3", 303, 3},
	} {
		v := url.Values{"action": {"versions"}, "archive": {roots.id}, "revision": {record.revision}, "overrides": {settingsOverrideToken(roots.configuration)}, "keep": {tc.keep}, "newest": {tc.newest}}
		if w := request(h, postRequest("/settings/storage", session, v)); w.Code != tc.status || read() != tc.want {
			t.Fatalf("%s %s: %d, %d kept: %s", tc.keep, tc.newest, w.Code, read(), w.Body.String())
		}
	}
}

// Whatever a download waits for, removals that were interrupted go on.
func TestRemovalGoesOnBesideDownload(t *testing.T) {
	ctx := t.Context()
	f := newVersionFixture(t, versionTranscript)
	catMust(t, saveCompanionVersionPolicy(ctx, f.r.catalogue, 0))
	for _, v := range "123" {
		f.body = func(string) string { return string(v) }
		f.fetch(t)
	}
	declaration := f.strings(t, `SELECT declaration_id FROM companion_declarations`)[0]
	catMust(t, saveCompanionVersionPolicy(ctx, f.r.catalogue, 1))
	if e := trimCompanionVersions(ctx, f.r, testPodcastID, declaration, func(at string) error {
		if at == "recording-journaled" {
			return errors.New("stopped")
		}
		return nil
	}); e == nil || len(f.strings(t, `SELECT asset_id FROM companion_removals`)) == 0 {
		t.Fatal("no removal waits", e)
	}
	catMust(t, f.r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO companion_file_intents(podcast_id,declaration_id,stage,dir_mount,dir_device,dir_inode,source_generation,generation,effective,phase) VALUES(?,?,'x','1','1','1',0,0,'https://example.invalid/x','receiving')`, testPodcastID, declaration)
		return e
	}))
	newScheduler(ctx, &App{Roots: f.r}).retryCompanionFileIntent(ctx)
	if v := f.strings(t, `SELECT asset_id FROM companion_removals WHERE phase!='removed'`); len(v) != 0 {
		t.Fatal("still waiting", v)
	}
}
