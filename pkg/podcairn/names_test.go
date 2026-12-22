package podcairn

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func TestReadableName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"The Daily", "the-daily"},
		{"Dan Carlin's Hardcore History", "dan-carlins-hardcore-history"},
		{"What’s Up? #42", "whats-up-42"},
		{"WTF with Marc Maron!", "wtf-with-marc-maron"},
		{"  Spaces   Everywhere  ", "spaces-everywhere"},
		{"already-kebab", "already-kebab"},
		{"snake_case", "snake-case"},
		{"AC/DC", "ac-dc"},
		{"12/2026", "12-2026"},
		{`a/b\c:d`, "a-b-c-d"},
		{"Über Podcast — Große Straße", "über-podcast-große-straße"},
		{"U\u0308ber", "über"},
		{"Подкаст о науке №7", "подкаст-о-науке-7"},
		{"歴史を面白く学ぶ！コテンラジオ", "歴史を面白く学ぶ-コテンラジオ"},
		{"はひふへほ\u3099", "はひふへぼ"},
		{"विज्ञान की बात", "विज्ञान-की-बात"},
		{"بودكاست ٢٠٢٦", "بودكاست-٢٠٢٦"},
		{"\U0001f399\ufe0f Live", "live"},
		{"Top 1\ufe0f\u20e3", "top-1"},
		{"\u0301stray", "stray"},
		{"..hidden.", "hidden"},
		{"trailing. ", "trailing"},
		{"\u202egnp.exe", "gnp-exe"},
		{"a\u200bb\u2066c\u00add\ufeff", "abcd"},
		{"\u3164\u115f\u034f", ""},
		{"line\nbreak\x00", "line-break"},
		{"bad\xffbyte", "bad-byte"},
		{"---", ""},
		{"", ""},
	} {
		if got := readableName(tc.in, 100); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
	for in, want := range map[string]string{"CON": "con-podcast", "Com1": "com1-podcast", "Lpt9": "lpt9-podcast", "Console": "console", "com": "com"} {
		if got := folderName(in); got != want {
			t.Errorf("%q: folder %q, want %q", in, got, want)
		}
	}
}

func TestReadableNameLimit(t *testing.T) {
	for _, s := range []string{strings.Repeat("ß", 100), strings.Repeat("歴", 100), strings.Repeat("कि", 100), strings.Repeat("x\u0323\u0301", 100), strings.Repeat("ab-", 100), strings.Repeat("\u1112\u1161\u11ab\u1100\u1161\u11f0", 50)} {
		full := readableName(s, 1<<20)
		for n := 1; n <= 100; n++ {
			got := readableName(s, n)
			if len(got) > n || !utf8.ValidString(got) || !norm.NFC.IsNormalString(got) || !strings.HasPrefix(full, got) || strings.HasSuffix(got, "-") {
				t.Fatalf("limit %d: %q", n, got)
			}
			if rest := full[len(got):]; got != "" && norm.NFC.String(got)+norm.NFC.String(rest) != full {
				t.Fatalf("limit %d split a character: %q", n, got)
			}
		}
	}
	if got := readableName("aaक\u093f", 6); got != "aa" {
		t.Fatalf("vowel sign separated from its letter: %q", got)
	}
}

// A name that spells a private value of the feed is replaced, also when it
// uses letters that only look like or normalize to that value.
func TestReadableNamesNeverSpellPrivateValues(t *testing.T) {
	m := &PodcastMeta{FeedURL: "https://example.invalid/auth/synthetic-uber-path?token=synthetictoken12345", descriptiveMetadata: true}
	classifyMetadata(m, &EpisodeIndex{})
	for _, title := range []string{"Synthetic Uber Path", "Synthetic Über Path", "Ｓｙｎｔｈｅｔｉｃ Ｕｂｅｒ Ｐａｔｈ", "synthetic.token.12345", "ｓｙｎｔｈｅｔｉｃtoken12345"} {
		m.Title = title
		if got := publicFolderName(m); got != "podcast" {
			t.Errorf("%q: folder %q", title, got)
		}
		if got := publicFileName(m, &EpisodeEntry{Title: title}); got != "episode" {
			t.Errorf("%q: file %q", title, got)
		}
	}
	for title, want := range map[string]string{"Ünrelated Straße": "ünrelated-straße", "PodCairn private": "podcast", "???": "podcast"} {
		m.Title = title
		if got := publicFolderName(m); got != want {
			t.Errorf("%q: folder %q, want %q", title, got, want)
		}
	}
}

// Names in other scripts survive acquisition, a restart and a full backup.
func TestUnicodeNamesLifecycle(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	feed := bytes.ReplaceAll(nativeTestFeed(2), []byte("Synthetic archive"), []byte("Große Straße"))
	feed = bytes.ReplaceAll(feed, []byte("<title>Episode 1<"), []byte("<title>第一回：はじめに<"))
	feed = bytes.ReplaceAll(feed, []byte("<title>Episode 2<"), []byte("<title>Выпуск 2/2026<"))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/audio/") {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, feed, "application/rss+xml"), nil
	})
	catMust(t, os.Mkdir(filepath.Join(media, "GROSSE-STRASSE"), 0700))
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/one.xml")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if folder != "große-straße-2" {
		t.Fatalf("case-insensitive collision not avoided: %q", folder)
	}
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	}
	want := []string{"2026-01-01-第一回-はじめに.mp3", "2026-01-02-выпуск-2-2026.mp3"}
	check := func(media string) {
		t.Helper()
		for _, name := range want {
			repairBytes(t, filepath.Join(media, folder, name), raw)
		}
	}
	check(media)
	catMust(t, r.Close())
	catMust(t, os.Remove(filepath.Join(media, "GROSSE-STRASSE")))
	cfg := Config{ConfigDir: config, MediaDir: media, MediaPermissionProfile: "shared", ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		check(target.MediaDir)
	}
}

func TestPreviewFolderName(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, bytes.ReplaceAll([]byte(previewFixture), []byte("Ages & Empires"), []byte("Größe")), "application/rss+xml"), nil
	})
	catMust(t, os.Mkdir(filepath.Join(anchorDir(app.Roots.media), "Synthetic-Größe"), 0700))
	preview := func(n int) url.Values {
		t.Helper()
		w := request(h, postRequest("/add/rss-preview", s, url.Values{"url": {fmt.Sprintf("https://publisher.example/%d", n)}}))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `name="folder" value="synthetic-größe-2"`) {
			t.Fatalf("suggested folder missing: %d %s", w.Code, regexp.MustCompile(`name="folder"[^>]*`).FindString(w.Body.String()))
		}
		return url.Values{"choice": {managementHidden(t, w.Body.String(), "choice")}, "confirm": {"yes"}}
	}
	form := preview(1)
	for name, code := range map[string]int{"": 422, "...": 422, "podcairn-private": 422, strings.Repeat("ß", 41): 422, "SYNTHETIC GRÖSSE": 409} {
		form.Set("folder", name)
		if w := request(h, postRequest("/add/confirm", s, form)); w.Code != code {
			t.Fatalf("%q: status %d, want %d", name, w.Code, code)
		}
	}
	form["folder"] = []string{"a", "b"}
	if w := request(h, postRequest("/add/confirm", s, form)); w.Code != 400 {
		t.Fatal("ambiguous folder accepted")
	}
	// The refusals above left the preview usable.
	form.Set("folder", " Meine/Größe ")
	w := request(h, postRequest("/add/confirm", s, form))
	if w.Code != 202 || !strings.Contains(w.Body.String(), "folder is named meine-größe.") {
		t.Fatalf("chosen folder not accepted: %d", w.Code)
	}
	job, _ := app.scheduler.pop()
	app.scheduler.runJob(job)
	if info, e := os.Stat(filepath.Join(anchorDir(app.Roots.media), "meine-größe")); e != nil || !info.IsDir() {
		t.Fatal("chosen folder not created")
	}
	// A name taken between confirmation and the job is refused, not renamed.
	form = preview(2)
	form.Set("folder", "later")
	if w = request(h, postRequest("/add/confirm", s, form)); w.Code != 202 {
		t.Fatal("free folder refused")
	}
	catMust(t, os.Mkdir(filepath.Join(anchorDir(app.Roots.media), "Later"), 0700))
	job, _ = app.scheduler.pop()
	app.scheduler.runJob(job)
	if app.scheduler.jobStatus(job.id) != "failed" {
		t.Fatal("occupied folder reused")
	}
	if _, e := os.Stat(filepath.Join(anchorDir(app.Roots.media), "later")); !os.IsNotExist(e) {
		t.Fatal("another folder was created")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 2)
}

func TestAvailableFolderFitsLimit(t *testing.T) {
	r, _, media := syntheticArchive(t)
	base := strings.Repeat("ß", 40)
	catMust(t, os.Mkdir(filepath.Join(media, base), 0700))
	name, e := availableFolder(t.Context(), r, base)
	catMust(t, e)
	if name != strings.Repeat("ß", 39)+"-2" || folderName(name) != name {
		t.Fatalf("suggested folder %q cannot be confirmed", name)
	}
}
