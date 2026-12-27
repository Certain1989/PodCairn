package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const faultSecret = "Synthetic private words in a fault"

// forceFault makes every check with this name fail like a program fault does.
func forceFault(t *testing.T, name string) (calls *atomic.Int32) {
	t.Helper()
	calls = &atomic.Int32{}
	f := func(what string) {
		if what == name {
			calls.Add(1)
			panic(faultSecret)
		}
	}
	faultProbe.Store(&f)
	t.Cleanup(func() { faultProbe.Store(nil) })
	return calls
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureFaultLog(t *testing.T) *lockedBuffer {
	t.Helper()
	out, previous := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return out
}

// Every check of something foreign ends with a fault as it does with something
// that it refuses.
func TestFaultRefusesOnlyWhatIsChecked(t *testing.T) {
	ctx := t.Context()
	var picture bytes.Buffer
	catMust(t, jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	open := func(name string, b []byte) *intentFile {
		dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "files")))
		catMust(t, e)
		catMust(t, os.WriteFile(filepath.Join(dir.Name(), name), b, 0600))
		f, e := inspectIntentFile(dir, name)
		catMust(t, e)
		t.Cleanup(func() { f.close(); dir.Close() })
		return f
	}
	file := open("picture", picture.Bytes())
	utf16 := open("transcript", []byte("\xff\xfeh\x00i\x00"))
	for _, c := range []struct {
		name string
		kind error
		run  func() error
	}{
		{"audio", errMediaHeld, func() error {
			_, e := inspectCatalogueMedia(ctx, bytes.NewReader(raw), int64(len(raw)), mediaGeneric, catalogueJob{})
			return e
		}},
		{"downloaded audio", errMediaHeld, func() error {
			_, e := qualifyCatalogueMedia(ctx, nil, nil, 0, mediaGeneric, catalogueJob{}, nil)
			return e
		}},
		{"decoded audio", errMediaHeld, func() error {
			_, e := qualifyDecodedCandidate(ctx, nil, "", nil, qualifiedMedia{}, false)
			return e
		}},
		{"small extra", errMediaHeld, func() error {
			_, _, e := projectSmallCompanion(ctx, nil, "", "", "", false, companionAsset{}, PodcastMeta{})
			return e
		}},
		{"downloaded extra", errMediaHeld, func() error { return qualifyCompanionFileOriginal(ctx, file, artworkKind, "") }},
		{"transcript", errMediaHeld, func() error {
			return withDecodedTranscript(ctx, companionFilePresentation{f: utf16, encoding: "utf-16le", skip: 2}, func(r io.Reader) error {
				_, e := io.Copy(io.Discard, r)
				return e
			})
		}},
		{"picture file", errCover, func() error { _, e := largeArtwork(ctx, file, true); return e }},
		{"picture", errCover, func() error { _, e := safeCoverBounded(ctx, picture.Bytes(), maxCoverBytes); return e }},
		{"feed", errXMLBounds, func() error {
			_, e := parseWholeFeed([]byte(nativeManagementFeed), nil, "https://example.invalid/feed", resourceBudgets{})
			return e
		}},
		{"damaged feed", errXMLBounds, func() error {
			_, e := parseFeedScopedWithBudgets([]byte(nativeManagementFeed), nil, "https://example.invalid/feed", resourceBudgets{})
			return e
		}},
		{"feed entries", errXMLBounds, func() error { return prepareFeedIdentities(ctx, nil, "", &RSSFeed{}, true) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := captureFaultLog(t)
			calls := forceFault(t, c.name)
			e := c.run()
			if calls.Load() == 0 || !errors.Is(e, c.kind) || !errors.Is(e, errCheckFault) {
				t.Fatal(calls.Load(), e)
			}
			if s := log.String(); strings.Contains(s, faultSecret) || !strings.Contains(s, "faults_test.go") && !strings.Contains(s, "podcairn.") {
				t.Fatal(s)
			}
			if !coverDecode.TryLock() {
				t.Fatal("picture decoder still in use")
			}
			coverDecode.Unlock()
		})
	}
	t.Run("podcast search", func(t *testing.T) {
		forceFault(t, "podcast search")
		d := newDirectoryLookup(Config{DirectoryApple: "true"})
		report, _ := d.search(ctx, "Field Notes", "DE", "all")
		if len(report.Results) != 0 || len(report.Unavailable) != 1 {
			t.Fatal(report)
		}
	})
}

// The feed goes on without a file whose check has a fault. It is no result, so
// the next start lists the file again.
func TestFaultLeavesFeedUsableNative(t *testing.T) {
	v := newCheckedArchive(t)
	whole := v.list()
	count := func() (n int) {
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT count(*) FROM picture_checks WHERE whole=0 OR servable=0`).Scan(&n)
		}))
		return n
	}
	unfit := count()
	for _, name := range []string{"recording", "audio", "extra", "small extra", "picture file"} {
		t.Run(name, func(t *testing.T) {
			v.t = t
			v.write(`DELETE FROM delivery_checks`)
			v.write(`DELETE FROM picture_checks`)
			v.restart(rssFeedLook)
			calls := forceFault(t, name)
			list := v.list()
			for range 200 {
				if list != "later" {
					break
				}
				time.Sleep(25 * time.Millisecond)
				list = v.list()
			}
			if calls.Load() == 0 || list == "later" || !strings.Contains(list, "</rss>") {
				t.Fatal(calls.Load(), len(list))
			}
			if name == "recording" && strings.Contains(list, "<item>") {
				t.Fatal("a file that could not be checked is listed")
			}
			d := v.g.delivery
			d.mu.Lock()
			left := len(d.proofBusy) + len(d.companionProofs.busy) + d.proofWorkers + d.companionProofs.workers
			d.mu.Unlock()
			if left != 0 || count() != unfit {
				t.Fatal("left behind", left, count())
			}
			faultProbe.Store(nil)
			v.restart(rssFeedLook)
			if v.list() != whole {
				t.Fatal("a fault was remembered after a restart")
			}
		})
	}
	v.t = t
	t.Run("feed preparation", func(t *testing.T) {
		v.t = t
		v.restart(rssFeedLook)
		calls := forceFault(t, "feed preparation")
		d := v.g.delivery
		d.startPreparing(nil)
		d.prepare(v.id)
		for range 400 {
			if calls.Load() > 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if calls.Load() < 2 || v.list() != whole || v.r.catalogue.recoveryRequired() {
			t.Fatal("feed unusable", calls.Load())
		}
	})
	v.t = t
}

// A new recording whose check has a fault is kept and held.
func TestFaultHoldsDownload(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, name := range []string{"audio", "decoded audio"} {
		t.Run(name, func(t *testing.T) {
			r, _, target, _, _, _ := protectionRecoveryFixture(t, false)
			ctx := t.Context()
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			forceFault(t, name)
			unlock := lockPodcast(j.podcast)
			defer unlock()
			_ = ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j)
			var phase, code string
			var kept bool
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT phase,coalesce(error_code,''),EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=e.episode_id) FROM episodes e WHERE episode_id=?`, target).Scan(&phase, &code, &kept)
			}))
			if phase != "archived" && phase != "held" || phase == "archived" && !kept || r.catalogue.recoveryRequired() {
				t.Fatal(phase, code, kept)
			}
		})
	}
}

// Transactions and their admission end with a fault inside them.
func TestFaultInCatalogueUse(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	fault := func(f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatal("no fault")
			}
		}()
		f()
	}
	fault(func() {
		_ = c.write(t.Context(), func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE podcasts SET title='changed'`)
			catMust(t, e)
			panic(faultSecret)
		})
	})
	fault(func() { _ = c.read(t.Context(), func(*sql.Conn) error { panic(faultSecret) }) })
	var changed int
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT count(*) FROM podcasts WHERE title='changed'`).Scan(&changed)
	}))
	if changed != 0 || c.recoveryRequired() {
		t.Fatal(changed, c.recoveryRequired())
	}
}

// Work in an unknown state ends the service in order.
func TestFaultStopsUnknownWork(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	log := captureFaultLog(t)
	func() {
		defer r.catalogue.stopOnFault("deletion")
		panic(faultSecret)
	}()
	if !r.catalogue.recoveryRequired() || strings.Contains(log.String(), faultSecret) {
		t.Fatal(r.catalogue.recoveryRequired(), log.String())
	}
}

func TestFaultEndsBackupAndBulk(t *testing.T) {
	t.Run("backup", func(t *testing.T) {
		r, _, _ := syntheticArchive(t)
		forceFault(t, "backup")
		s := newSnapshotScheduler(t.Context(), r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
		ok, e := s.start(t.Context(), time.Now(), true)
		if e != nil || !ok {
			t.Fatal(ok, e)
		}
		s.wg.Wait()
		v, e := loadSnapshotSchedule(t.Context(), r.catalogue)
		if e != nil || v.Result != "snapshot-unverified" || s.active || r.catalogue.recoveryRequired() {
			t.Fatal(v.Result, s.active, e)
		}
	})
	t.Run("bulk", func(t *testing.T) {
		app, id := nativeManagementApp(t, nativeManagementFeed)
		forceFault(t, "bulk")
		m, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
		catMust(t, e)
		target := bulkTarget{id, m.Generation, m.SourceGeneration}
		const session = "synthetic-session"
		state, e := app.bulk.replace(session, "", bulkState{Action: "pause", Preview: true, Targets: []bulkTarget{target}, Results: []bulkResult{{Target: target, Outcome: bulkReady}}})
		catMust(t, e)
		h := containRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			app.handleBulk(w, r)
		}))
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/bulk", strings.NewReader(url.Values{"operation": {"apply"}, "revision": {state.Revision}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		catMust(t, req.ParseForm())
		h.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), csrfContextKey{}, session)))
		if w.Code != 500 || !strings.Contains(w.Body.String(), faultText) {
			t.Fatal(w.Code, w.Body.String())
		}
		state, e = app.bulk.read(session)
		if e != nil || state.Running || len(state.Results) != 1 || state.Results[0].Outcome == bulkReady {
			t.Fatal(state, e)
		}
	})
	t.Run("notifications", func(t *testing.T) {
		app, _ := nativeManagementApp(t, nativeManagementFeed)
		calls := forceFault(t, "notifications")
		ctx, cancel := context.WithCancel(t.Context())
		w := newNotificationWorker(ctx, app)
		go w.run()
		time.Sleep(2500 * time.Millisecond)
		cancel()
		<-w.done
		if calls.Load() != 1 || app.Roots.catalogue.recoveryRequired() {
			t.Fatal(calls.Load())
		}
	})
}

// A request ends with an error, or is cut off if its answer has begun.
func TestFaultInRequest(t *testing.T) {
	log := captureFaultLog(t)
	s := httptest.NewServer(containRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/begun":
			_, _ = io.WriteString(w, "half")
			_ = http.NewResponseController(w).Flush()
		case "/aborted":
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		panic(faultSecret)
	})))
	defer s.Close()
	resp, e := http.Get(s.URL + "/")
	catMust(t, e)
	b, e := io.ReadAll(resp.Body)
	resp.Body.Close()
	if e != nil || resp.StatusCode != 500 || !strings.Contains(string(b), faultText) || strings.HasPrefix(resp.Header.Get("Content-Type"), "application/rss") {
		t.Fatal(resp.StatusCode, string(b), e)
	}
	if resp, e = http.Get(s.URL + "/begun"); e == nil {
		_, e = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if e == nil {
		t.Fatal("a begun answer looks complete")
	}
	if _, e = http.Get(s.URL + "/aborted"); e == nil {
		t.Fatal("not aborted")
	}
	if out := log.String(); strings.Contains(out, faultSecret) || strings.Count(out, "during=request") != 2 {
		t.Fatal(out)
	}
}
