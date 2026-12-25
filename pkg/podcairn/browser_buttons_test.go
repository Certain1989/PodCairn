//go:build browser

package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"text/template/parse"
	"time"
)

// Buttons that another browser test presses, with what that test names there.
var buttonsPressedElsewhere = map[string]string{
	"layout logout: Sign out":                           `form[action="/auth/oidc/logout"]`,
	"podcast reconciliation-resources: Download extras": `form[action$="/reconciliation-resources"] button`,
}

var (
	buttonMarkup   = regexp.MustCompile(`(?s)<button\b.*?</button>`)
	buttonForm     = regexp.MustCompile(`(?s)<form\b.*?action="((?:\{\{.*?\}\}|[^"{])*)"`)
	markupTag      = regexp.MustCompile(`(?s)<(?:\{\{.*?\}\}|[^>{])*>`)
	templateElse   = regexp.MustCompile(`\{\{\s*else.*?\}\}`)
	templateAction = regexp.MustCompile(`\{\{.*?\}\}`)
)

// templateButtons names every button of a page template by its page, the last
// part of its form's address and its words, keyed by the position in the source.
func templateButtons(t *testing.T, file string) map[int]string {
	t.Helper()
	raw, e := templateFiles.ReadFile("templates/" + file)
	catMust(t, e)
	source, names, seen := string(raw), map[int]string{}, map[string]int{}
	for _, at := range buttonMarkup.FindAllStringIndex(source, -1) {
		target := ""
		if start := strings.LastIndex(source[:at[0]], "<form"); start > strings.LastIndex(source[:at[0]], "</form>") {
			address := templateElse.ReplaceAllString(buttonForm.FindStringSubmatch(source[start:at[0]])[1], "|")
			address = strings.Trim(templateAction.ReplaceAllString(address, ""), "/")
			target = " " + address[strings.LastIndex(address, "/")+1:]
		}
		words := templateElse.ReplaceAllString(markupTag.ReplaceAllString(source[at[0]:at[1]], ""), "|")
		name := strings.TrimSuffix(file, ".html") + target + ": " + strings.Join(strings.Fields(templateAction.ReplaceAllString(words, "")), " ")
		if seen[name]++; seen[name] > 1 {
			name += fmt.Sprintf(" (%d)", seen[name])
		}
		names[at[0]] = name
	}
	return names
}

// markButtons gives every button of the loaded pages its name, so that the
// browser can report which button of which template it pressed.
func markButtons(t *testing.T, pages map[string]*template.Template) []string {
	t.Helper()
	files, all := map[string]map[int]string{}, []string{}
	var mark func(string, parse.Node)
	mark = func(file string, node parse.Node) {
		switch n := node.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, child := range n.Nodes {
					mark(file, child)
				}
			}
		case *parse.IfNode:
			mark(file, n.List)
			mark(file, n.ElseList)
		case *parse.RangeNode:
			mark(file, n.List)
			mark(file, n.ElseList)
		case *parse.WithNode:
			mark(file, n.List)
			mark(file, n.ElseList)
		case *parse.TextNode:
			parts := strings.Split(string(n.Text), "<button")
			at := int(n.Pos) + len(parts[0])
			for i, part := range parts[1:] {
				name := files[file][at]
				if name == "" {
					t.Fatalf("button without a name in %s at %d", file, at)
				}
				parts[i+1] = ` data-test-button="` + template.HTMLEscapeString(name) + `"` + part
				at += len("<button") + len(part)
			}
			n.Text = []byte(strings.Join(parts, "<button"))
		}
	}
	for _, page := range pages {
		for _, part := range page.Templates() {
			if part.Tree == nil {
				continue
			}
			file := part.Tree.ParseName
			if _, ok := files[file]; !ok {
				files[file] = templateButtons(t, file)
				for _, name := range files[file] {
					all = append(all, name)
				}
			}
			mark(file, part.Tree.Root)
		}
	}
	slices.Sort(all)
	return all
}

type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (stalledBody) Close() error               { return nil }

// Every button of every page is pressed with the mouse in a real browser, in an
// archive that has each situation in which one of them appears. A new button
// fails here until the browser presses it, too.
func TestRealBrowserEveryButton(t *testing.T) {
	if os.Getenv("BROWSER_BIN") == "" {
		t.Fatal("BROWSER_BIN required for actual browser regression")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, config, media := syntheticArchive(t)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	corrected := taggedMP3(t, "Corrected")
	healthy, damaged := damagedMP3(t)
	var later, healed, silent atomic.Bool
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		status := func(code int) (*http.Response, error) {
			w := syntheticResponse(req, nil, "")
			w.StatusCode = code
			return w, nil
		}
		part := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
		if len(part) == 3 && part[0] == "audio" {
			name, file := part[1], part[2]
			// Different bytes for every address, as real episodes have.
			raw := append(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x14TIT2\x00\x00\x00\x0a\x00\x00\x03"), []byte((name + file + "         ")[:9])...), audio...)
			switch {
			case name == "slow" || name == "stalled" && later.Load():
				w := syntheticResponse(req, raw, "audio/mpeg")
				w.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(strings.NewReader(string(raw[:200])), stalledBody{req.Context()}), stalledBody{req.Context()}}
				return w, nil
			case name == "gone":
				return status(404)
			case name == "held" && file == "2.mp3" && !healed.Load():
				return syntheticResponse(req, []byte("<html>Not yet</html>"), "text/html"), nil
			case name == "defective" && !later.Load():
				raw = damaged
			case name == "defective":
				raw = healthy
			case strings.HasPrefix(file, "new"):
				raw = corrected
			}
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		if len(part) != 2 || part[0] != "feed" {
			return status(404)
		}
		name, items, prefix, title := part[1], 3, part[1], "Part"
		if name == "hangs" && silent.Load() {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		switch name {
		case "ended":
			if later.Load() {
				return status(403)
			}
		case "long":
			items = 60
		case "changed":
			items = 6
		case "moved":
			name, prefix = "moving", "moving"
		case "renumbered":
			if later.Load() {
				prefix, title = "second", "Another part"
			}
		}
		var show, body strings.Builder
		fmt.Fprintf(&show, `<title>%s stories</title>`, name)
		if part[1] == "moving" {
			show.WriteString(`<itunes:new-feed-url>https://media.invalid/feed/moved</itunes:new-feed-url>`)
		}
		for i := 1; i <= items; i++ {
			file := fmt.Sprint(i)
			if name == "changed" && later.Load() {
				file = "new" + file
			}
			fmt.Fprintf(&body, `<item><guid>%s-%d</guid><title>%s %d of %s</title><pubDate>%s</pubDate><enclosure url="https://media.invalid/audio/%s/%s.mp3" type="audio/mpeg"/>`,
				prefix, i, title, i, name, time.Date(2025, 11, i, 6, 0, 0, 0, time.UTC).Format(time.RFC1123Z), name, file)
			switch name {
			case "formats":
				fmt.Fprintf(&body, `<enclosure url="https://media.invalid/audio/%s/%d.flac" type="audio/flac" length="9"/>`, name, i)
			case "versions":
				body.WriteString(supplementItem)
			}
			body.WriteString(`</item>`)
		}
		return syntheticResponse(req, []byte(`<rss xmlns:podcast="`+podcastNamespace+`" xmlns:itunes="`+itunesNS+`"><channel>`+show.String()+body.String()+`</channel></rss>`), "application/rss+xml"), nil
	})

	write := func(query string, args ...any) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, query, args...); return e }))
	}
	ids, pages := map[string]string{}, map[string]string{}
	// Empty podcasts stay paused and have no audio; the others are complete.
	for _, name := range []string{"changed", "gone", "publisher", "backup", "defective", "stalled", "held", "moving", "renumbered", "hangs", "calm", "slow", "long", "empty", "unused", "formats", "versions", "deleted", "ended"} {
		id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed/"+name)
		catMust(t, e)
		ids[name], pages[name] = id, "/podcasts/"+publicID(id)
		if slices.Contains([]string{"slow", "long", "empty", "unused", "formats", "versions"}, name) {
			_, e = setCataloguePause(ctx, r, id, true, nil)
			catMust(t, e)
			continue
		}
		for {
			job, e := selectCatalogueJob(ctx, r.catalogue, id, 0, true)
			if e != nil {
				break
			}
			switch {
			case name == "gone":
				failEpisode(t, r.catalogue, id, job.id, 404, time.Now().Add(-3*time.Hour))
				failEpisode(t, r.catalogue, id, job.id, 404, time.Now().Add(-2*time.Hour))
			case name == "held" && job.ordinal == 2:
				write(`UPDATE episodes SET phase='held',error_code='unsupported-content-type' WHERE episode_id=?`, job.id)
			default:
				catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
				if name == "defective" {
					examineStoredOriginal(ctx, r, job.id)
				}
				continue
			}
			if name == "gone" {
				break
			}
		}
	}
	catMust(t, r.Close())
	full := privateTestDir(t, filepath.Join(t.TempDir(), "full"))
	catMust(t, backupArchive(ctx, remapConfig(config, media, "shared"), full, false))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	r.configuration.RepairBackupDir = full
	later.Store(true)
	for range 2 {
		catMust(t, refreshCatalogue(ctx, r, client, ids["changed"], nil))
	}
	write(`UPDATE audio_changes SET seen_at=seen_at-90000000`)
	catMust(t, refreshCatalogue(ctx, r, client, ids["changed"], nil))
	catMust(t, refreshCatalogue(ctx, r, client, ids["moving"], nil))
	for _, name := range []string{"publisher", "backup", "stalled"} {
		folder, e := catalogueFolder(ctx, r.catalogue, ids[name])
		catMust(t, e)
		files, e := filepath.Glob(filepath.Join(media, folder, "*.mp3"))
		catMust(t, e)
		for _, file := range files {
			if name == "backup" {
				catMust(t, os.WriteFile(file, []byte("damaged"), 0640))
			} else {
				catMust(t, os.Remove(file))
			}
		}
		_, _ = verifyPodcast(ctx, r, ids[name], "")
	}
	for _, id := range ids {
		observeProblems(t, r.catalogue, id, time.Now())
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, ids["ended"])
	catMust(t, e)
	for _, hours := range []time.Duration{100, 50, 1} {
		catMust(t, recordSubscriptionFailure(ctx, r.catalogue, ids["ended"], "feed", int64(m.SourceGeneration), int64(m.Generation), &mediaHTTPFailure{status: 403}, time.Now().Add(-hours*time.Hour)))
	}
	policy, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, policy.revision(), "add", trustedNetworkRule{Name: "Synthetic host", CIDR: "10.0.0.9/32", Host: "media.example", Enabled: true}))

	var app *App
	var buttons []string
	backupStopped := make(chan struct{})
	g := newRSSNativeTLSConfigured(t, r, func(s *httptest.Server, a *App) {
		app = a
		buttons = markButtons(t, a.Tmpl)
		a.Client = client
		a.scheduler = newScheduler(ctx, a)
		a.backup = newSnapshotScheduler(ctx, r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
		a.notifications = newNotificationWorker(ctx, a)
		a.notifications.send = func(ctx context.Context, d notificationDestination, _ notificationEvent, admit notificationAdmission) notificationResult {
			_, _ = admit(ctx, d)
			return notificationResult{Status: "accepted"}
		}
		a.directory = newDirectoryLookup(Config{DirectoryApple: "true"})
		a.directory.client.Transport = directoryTestTransport(func(req *http.Request) (*http.Response, error) {
			return directoryTestResponse(req, 200, `{"results":[{"kind":"podcast","trackName":"Found stories","feedUrl":"https://media.invalid/feed/found","artworkUrl100":"https://media.invalid/image.png"}]}`), nil
		})
		// Situations that arise between two presses.
		served := s.Config.Handler
		s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var e error
			switch req.URL.Path {
			case "/test/heal":
				healed.Store(true)
			case "/test/silent":
				silent.Store(true)
			case "/test/rules-restored":
				e = r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET network_review_required=1`); return e })
			case "/test/restored":
				e = r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE rss_grants SET restore_pending=1`); return e })
			case "/test/backup-running":
				_, _, e = a.backup.claim(ctx, time.Now(), true)
				work, stop := context.WithCancel(ctx)
				a.backup.mu.Lock()
				a.backup.active, a.backup.cancel = true, stop
				a.backup.mu.Unlock()
				go func() { <-work.Done(); close(backupStopped) }()
			default:
				served.ServeHTTP(w, req)
				return
			}
			if e != nil {
				http.Error(w, e.Error(), 500)
			}
		})
	})
	done := make(chan struct{})
	go func() { defer close(done); app.scheduler.run(time.Hour) }()
	go app.notifications.run()
	defer func() { cancel(); <-done; <-app.notifications.done; app.backup.wg.Wait() }()

	opml := filepath.Join(t.TempDir(), "import.opml")
	catMust(t, os.WriteFile(opml, []byte(`<opml version="2.0"><body><outline type="rss" text="Imported" xmlUrl="https://media.invalid/feed/imported"/></body></opml>`), 0600))
	places, e := json.Marshal(pages)
	catMust(t, e)
	timeout, stop := context.WithTimeout(ctx, 180*time.Second)
	defer stop()
	cmd := exec.CommandContext(timeout, "node", "../../tools/test-browser-forms.mjs", os.Getenv("BROWSER_BIN"), g.server.URL, browserCaptureDir(t), opml, string(places), "", "", "buttons")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	output, e := cmd.CombinedOutput()
	t.Log(string(output))
	catMust(t, e)
	select {
	case <-backupStopped:
	default:
		t.Error("the running backup was not stopped")
	}
	driver, e := os.ReadFile("../../tools/test-browser-forms.mjs")
	catMust(t, e)
	for _, name := range buttons {
		pressed := strings.Contains(string(output), "\npressed "+name+"\n")
		if place, ok := buttonsPressedElsewhere[name]; ok {
			if pressed || !strings.Contains(string(driver), place) {
				t.Errorf("%s: no longer pressed only by another test", name)
			}
		} else if !pressed {
			t.Errorf("never pressed: %s. Add it to tools/browser-buttons.mjs", name)
		}
	}
	catMust(t, r.catalogue.fullIntegrity(t.Context()))
}
