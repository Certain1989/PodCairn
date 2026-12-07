package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestActivityResponseLengthAndBoundedHistory(t *testing.T) {
	var activity acquisitionActivity
	for _, tc := range []struct {
		name     string
		declared int64
		body     string
		want     int64
		err      error
	}{
		{"unknown", -1, "sample", -1, nil}, {"matching", 6, "sample", 6, nil}, {"too-long", 8, "sample", -1, errMediaLength}, {"too-short", 3, "sample", -1, errMediaLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, op := activity.begin(t.Context(), "Audio acquisition", testPodcastID, testEpisodeID)
			r := &http.Response{StatusCode: 200, ContentLength: tc.declared, Body: io.NopCloser(strings.NewReader(tc.body))}
			observeAcquisitionResponse(ctx, r)
			b, e := io.ReadAll(r.Body)
			catMust(t, e)
			catMust(t, r.Body.Close())
			v := activity.snapshot()
			if string(b) != tc.body || len(v.Running) != 1 || v.Running[0].Bytes != int64(len(tc.body)) || v.Running[0].Declared != tc.want || v.Running[0].State == "Episode archived" {
				t.Fatal(v)
			}
			op.finish(activityOutcome(tc.err, "Episode archived"))
			v = activity.snapshot()
			if len(v.Running) != 0 || v.Recent[0].State != activityOutcome(tc.err, "Episode archived") {
				t.Fatal(v)
			}
		})
	}
	// More terminal observations and simultaneous operations than the window.
	var ops []*activityOperation
	for i := 0; i < activityActiveLimit+3; i++ {
		_, op := activity.begin(t.Context(), "Companion acquisition", testPodcastID, "")
		ops = append(ops, op)
	}
	v := activity.snapshot()
	if len(v.Running) != activityActiveLimit || v.Omitted != 3 {
		t.Fatal(v)
	}
	var wg sync.WaitGroup
	for _, op := range ops {
		wg.Add(1)
		go func(op *activityOperation) {
			defer wg.Done()
			op.update(func(v *acquisitionObservation) { v.Bytes++ })
			op.finish("Incomplete — cancelled")
			op.finish("cancelled")
		}(op)
	}
	wg.Wait()
	v = activity.snapshot()
	if len(v.Running) != 0 || v.Omitted != 0 {
		t.Fatal(v)
	}
	for i := 0; i < activityHistorySize+10; i++ {
		_, op := activity.begin(t.Context(), "Feed refresh", testPodcastID, "")
		op.finish("Feed refresh complete (not media acquisition)")
	}
	if v = activity.snapshot(); len(v.Recent) != activityHistorySize {
		t.Fatal(len(v.Recent))
	}
	// A process restart creates no synthetic terminal or poll observations.
	var restarted acquisitionActivity
	if v = restarted.snapshot(); len(v.Recent) != 0 || !v.NextTick.IsZero() {
		t.Fatal(v)
	}
}

// A real native coordinator turn receives the audio in two reads. Pause the
// synthetic transport after the first chunk, not the scheduler or catalogue.
type activityGatedBody struct {
	ctx     context.Context
	body    *bytes.Reader
	first   bool
	waiting chan struct{}
	resume  chan struct{}
}

func (b *activityGatedBody) Read(p []byte) (int, error) {
	if !b.first {
		b.first = true
		return b.body.Read(p[:min(len(p), 512)])
	}
	if b.waiting != nil {
		close(b.waiting)
		b.waiting = nil
		select {
		case <-b.resume:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
	}
	return b.body.Read(p)
}
func (b *activityGatedBody) Close() error { return nil }

func TestActivityNativeAcquisitionAndPolling(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lengthMode  int
		cancel      bool
		wantArchive bool
	}{
		{"known", 0, false, true}, {"unknown", -1, false, true}, {"mismatch", 1, false, false}, {"interrupted", 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			roots, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt?key=synthetic-secret" type="text/plain"/>`)
			raw, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			waiting, resume := make(chan struct{}), make(chan struct{})
			var release sync.Once
			unblock := func() { release.Do(func() { close(resume) }) }
			defer unblock()
			client := &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "transcript") {
					return syntheticResponse(req, []byte("Synthetic words"), "text/plain"), nil
				}
				resp := syntheticResponse(req, raw, "audio/mpeg")
				if tc.lengthMode < 0 {
					resp.ContentLength = -1
				} else if tc.lengthMode > 0 {
					resp.ContentLength++
				}
				resp.Body = &activityGatedBody{ctx: req.Context(), body: bytes.NewReader(raw), waiting: waiting, resume: resume}
				return resp, nil
			})}}
			app := &App{Roots: roots, DataDir: media, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
			s := newScheduler(ctx, app)
			app.scheduler = s
			s.mediaReady[testPodcastID] = true
			p := s.startMedia(newPassBudget(media))
			if p == nil {
				t.Fatal("no native media pass")
			}
			stopped := make(chan struct{})
			go func() { defer close(stopped); s.stepMedia(p) }()
			defer func() {
				cancel()
				unblock()
				select {
				case <-stopped:
				case <-time.After(30 * time.Second):
					t.Error("native turn did not stop")
				}
			}()
			select {
			case <-waiting:
			case <-stopped:
				t.Fatal("turn ended before audio receipt")
			case <-time.After(30 * time.Second):
				t.Fatal("no response progress")
			}
			v := app.activity.snapshot()
			if len(v.Running) != 1 || v.Running[0].Kind != "Audio acquisition" || v.Running[0].Bytes != 512 || v.Running[0].State != "Receiving response" || len(v.Recent) == 0 || v.Recent[0].Kind != "Companion acquisition" || v.Recent[0].Resource != "transcript" {
				t.Fatalf("unexpected live state: %+v", v)
			}
			if tc.lengthMode < 0 && v.Running[0].Declared != -1 || tc.lengthMode == 0 && v.Running[0].Declared != int64(len(raw)) {
				t.Fatal("bad declared length", v.Running[0])
			}
			// Repeated reads in two sessions do not affect bytes, queue or catalogue.
			g := testGate(t, app)
			h := g.middleware(app.routes())
			one, two := sessionFor(t, g), sessionFor(t, g)
			for _, session := range []testSession{one, two} {
				req := protectedRequest("GET", "/activity/live", nil)
				req.AddCookie(session.cookie)
				res := request(h, req)
				body := res.Body.String()
				if res.Code != 200 || !strings.Contains(body, "512 B") || !strings.Contains(body, "Audio acquisition") || strings.Contains(body, "synthetic-secret") || strings.Contains(body, "example.invalid") || len(res.Result().Cookies()) != 0 || res.Header().Get("Cache-Control") != "no-store" {
					t.Fatal(res.Code, body)
				}
			}
			if app.activity.snapshot().Running[0].Bytes != 512 || s.hasQueued() {
				t.Fatal("polling drove work")
			}
			if tc.cancel {
				cancel()
			} else {
				unblock()
			}
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				t.Fatal("native turn did not finish")
			}
			v = app.activity.snapshot()
			if len(v.Running) != 0 || len(v.Recent) < 2 || v.Recent[0].Kind != "Audio acquisition" || strings.Contains(v.Recent[0].State, "Episode archived") != tc.wantArchive {
				t.Fatal(v)
			}
			n, e := nativeTestArchived(t.Context(), roots)
			catMust(t, e)
			if (n == 1) != tc.wantArchive {
				t.Fatal("terminal observation disagrees with catalogue", n)
			}
		})
	}
}

func TestActivityOverviewJobScopeAndRetry(t *testing.T) {
	app := browserDocumentApp(t)
	ctx := t.Context()
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET title='Example Publisher',paused=1,source_url='https://example.invalid/feed?key=synthetic-secret' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO upstream_retry VALUES(?,'media',2,?)`, testPodcastID, time.Now().Add(time.Hour).UnixMilli())
		return e
	}))
	g := testGate(t, app)
	h := g.middleware(app.routes())
	one, two := sessionFor(t, g), sessionFor(t, g)
	ids, e := app.scheduler.enqueue([]schedulerJob{{kind: "verify", podcastID: testPodcastID}, {kind: "repair-plan", podcastID: testPodcastID, episode: testEpisodeID, repair: repairJobSpec{authority: browserRepairAuthority(one.token)}}})
	catMust(t, e)
	app.Heartbeat.Mark(testPodcastID, time.Now().UTC())
	app.activity.tick(time.Now().Add(time.Hour))
	v, e := readActivityOverview(ctx, app, "", browserRepairAuthority(one.token))
	catMust(t, e)
	if len(v.Rows) != 1 || v.Rows[0].State != "paused" || !v.Rows[0].Polled || len(v.Rows[0].Retries) != 1 || v.Rows[0].Retries[0].Operation != "media" || len(v.Live.Jobs) != 2 {
		t.Fatal(v)
	}
	for _, session := range []testSession{one, two} {
		req := protectedRequest("GET", "/activity", nil)
		req.AddCookie(session.cookie)
		w := request(h, req)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "Example Publisher") || !strings.Contains(body, "paused") || !strings.Contains(body, "retry not before") || !strings.Contains(body, ids[0]) || strings.Contains(body, ids[1]) != (session.token == one.token) || strings.Contains(body, "synthetic-secret") {
			t.Fatal(w.Code, body)
		}
	}
	// A queued verification cancellation uses the existing authority and job ID.
	if !app.scheduler.cancelVerify(ids[0]) {
		t.Fatal("existing cancellation refused")
	}
	v = activityView{Live: app.activityLive(browserRepairAuthority(one.token))}
	if len(v.Live.Jobs) != 2 || v.Live.Jobs[1].State != "cancelled" {
		t.Fatal(v.Live)
	}
	// After restart the durable retry remains even though heartbeat/jobs reset.
	app.Heartbeat = NewPollHeartbeat()
	app.scheduler = newScheduler(ctx, app)
	v, e = readActivityOverview(ctx, app, "", "")
	catMust(t, e)
	if v.Rows[0].Polled || len(v.Rows[0].Retries) != 1 || len(v.Live.Jobs) != 0 {
		t.Fatal(v)
	}
	for _, path := range []string{"/activity?after=x", "/activity?after=" + testPodcastID + "&after=" + testPodcastID, "/activity/live?q=x"} {
		if w := request(h, protectedRequest("GET", path, nil)); w.Code != 400 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestStorageOverviewRecordedOwnership(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/one.txt" type="text/plain" language="en"/><podcast:transcript url="https://example.invalid/two.txt" type="text/plain" language="en"/><podcast:transcript url="https://example.invalid/large.txt" type="text/plain" language="de"/>`)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	small := []byte("Synthetic companion text.\n")
	line := []byte("Synthetic transcript line.\n")
	large := bytes.Repeat(line, int(maxCompanionBytes)/len(line)+2000)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/large.txt":
			return syntheticResponse(req, large, "text/plain"), nil
		default:
			return syntheticResponse(req, small, "text/plain"), nil
		}
	})
	for i := 0; i < 3; i++ {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("declaration not acquired", i)
		}
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var declarations, unique int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT current_id) FROM companion_declarations`).Scan(&declarations, &unique)
	}))
	if declarations != 3 || unique != 2 {
		t.Fatalf("dedup fixture %d / %d", declarations, unique)
	}
	v, e := readStorageOverview(ctx, r, "total", "", 0)
	catMust(t, e)
	a := v.Total
	if a.Archived != 1 || a.Audio != int64(len(raw)) || a.Blob != 0 || a.Files != int64(len(small)+len(large)) || a.Assets != 2 || a.Logical != int64(len(raw)+len(small)+len(large)) || !v.Database.Known || v.Database.Length <= 0 || !v.Config.Known || !v.Media.Shared {
		t.Fatalf("storage accounting: %+v", v)
	}
	// A foreign sparse file must not affect catalogue ownership totals.
	foreign, e := os.Create(filepath.Join(media, "foreign-sparse"))
	catMust(t, e)
	catMust(t, foreign.Truncate(1<<30))
	catMust(t, foreign.Close())
	w, e := readStorageOverview(ctx, r, "audio", "", 0)
	catMust(t, e)
	if w.Total != v.Total {
		t.Fatal("foreign path counted")
	}
	app := &App{Roots: r, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	res := request(h, protectedRequest("GET", "/storage?sort=companions", nil))
	if res.Code != 200 || !strings.Contains(res.Body.String(), "Same device and observation") || !strings.Contains(res.Body.String(), "not measured here") || strings.Contains(res.Body.String(), "example.invalid") {
		t.Fatal(res.Code, res.Body.String())
	}
	if body := res.Body.String(); !strings.Contains(body, `<a href="/storage" aria-current="page">Archive</a>`) || !strings.Contains(body, `<h1>Archive</h1>`) || !strings.Contains(body, `<title>Archive — PodCairn</title>`) {
		t.Fatal("archive overview must be clearly distinguished from storage settings")
	}
	for _, path := range []string{"/storage?sort=raw", "/storage?sort=audio&sort=total", "/storage?after=" + testPodcastID, "/storage?bytes=5"} {
		if res = request(h, protectedRequest("GET", path, nil)); res.Code != 400 {
			t.Fatal(path, res.Code)
		}
	}
}

func TestStorageOverviewProtectedAudio(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, "")
	raw, e := os.ReadFile("testdata/media/chapters-v3.mp3")
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	target, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if !target.protected {
		t.Fatal("protected original fixture")
	}
	v, e := readStorageOverview(ctx, r, "total", "", 0)
	catMust(t, e)
	if v.Total.Audio != int64(len(raw)) || v.Total.Archived != 1 {
		t.Fatalf("protected audio accounting: %+v", v.Total)
	}
}

func TestStorageDeviceLedgerAndSparseCatalogue(t *testing.T) {
	const gib = int64(1 << 30)
	var ledger diskLedger
	space := func() (int64, int64, error) { return 12 * gib, 20 * gib, nil }
	release, e := ledger.reserveDevice(11, space, 3*gib)
	catMust(t, e)
	defer release()
	other, e := ledger.reserveDevice(12, space, gib)
	catMust(t, e)
	defer other()
	a, b := ledger.storageSnapshot(11, space, "Configuration"), ledger.storageSnapshot(12, space, "Media")
	if a.Reserved != 3*gib || a.Headroom != 7*gib || b.Reserved != gib || b.Headroom != 9*gib {
		t.Fatal(a, b)
	}
	low := ledger.storageSnapshot(11, func() (int64, int64, error) { return gib, 20 * gib, nil }, "Low")
	if low.Headroom != 0 || !low.Known {
		t.Fatal(low)
	}
	bad := ledger.storageSnapshot(11, func() (int64, int64, error) { return 0, 0, errors.New("unavailable") }, "Bad")
	if bad.Known {
		t.Fatal(bad)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if f, e := ledger.reserveDevice(11, space, 1<<20); e == nil {
					f()
				}
				v := ledger.storageSnapshot(11, space, "Snapshot")
				if v.Known && (v.Reserved < 3*gib || v.Headroom < 0) {
					t.Error("invalid reservation snapshot", v)
				}
			}
		}()
	}
	wg.Wait()
	release()
	other()
	if v := ledger.storageSnapshot(11, space, "Released"); v.Reserved != 0 {
		t.Fatal(v)
	}
	dir, e := os.Open(t.TempDir())
	catMust(t, e)
	defer dir.Close()
	file, e := os.Create(filepath.Join(dir.Name(), catalogueName))
	catMust(t, e)
	defer file.Close()
	catMust(t, file.Truncate(gib))
	sparse := catalogueDiskStorage(dir, file)
	if !sparse.Known || sparse.Length != gib || sparse.Allocated >= sparse.Length {
		t.Fatal(sparse)
	}
	catMust(t, os.Rename(filepath.Join(dir.Name(), catalogueName), filepath.Join(dir.Name(), "other")))
	catMust(t, os.Symlink("other", filepath.Join(dir.Name(), catalogueName)))
	if v := catalogueDiskStorage(dir, file); v.Known {
		t.Fatal("followed symlink")
	}
	if v := catalogueDiskStorage(dir, nil); v.Known {
		t.Fatal("missing identity accepted")
	}
	// Distinct device observation is qualified with the actual retained
	// descriptors whenever the runtime supplies an independent tmpfs.
	shm, e := os.Open("/dev/shm")
	if e == nil {
		defer shm.Close()
		dev1, ok1 := rootDevice(dir)
		dev2, ok2 := rootDevice(shm)
		if ok1 && ok2 && dev1 != dev2 {
			c, m := rootStoragePair(&archiveRoots{config: dir, media: shm})
			if !c.Known || !m.Known || m.Shared || c.Device == m.Device {
				t.Fatal(c, m)
			}
		} else {
			t.Log("distinct actual filesystem unavailable; device-ledger tests still exercised")
		}
	} else {
		t.Log("distinct actual filesystem unavailable; device-ledger tests still exercised")
	}
	if _, _, e := availableDisk(dir); e != nil {
		t.Fatal(e)
	}
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(dir.Fd()), &st))
}

func TestStorageOverviewPaginationAndLargeHistory(t *testing.T) {
	app := browserDocumentApp(t)
	ctx := t.Context()
	c := app.Roots.catalogue
	const episodes = 32769
	const archives = 201
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=? WHERE podcast_id=?`, episodes+1, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`WITH RECURSIVE seq(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM seq WHERE i<?) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,ordinal) SELECT printf('%032x',i+1000),?,1767225600000,'guid',printf('episode-%d',i),'Episode','pending',i FROM seq`, episodes, testPodcastID); e != nil {
			return e
		}
		for i := 2; i <= archives; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("archive-%d", i)
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, "https://example.invalid/"+folder, folder); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
		}
		return nil
	}))
	start := time.Now()
	v, e := readStorageOverview(ctx, app.Roots, "episodes", "", 0)
	catMust(t, e)
	t.Logf("storage scan %d episodes / %d archives: %v", episodes, archives, time.Since(start))
	if v.Total.Episodes != episodes || v.Archives != archives || len(v.Rows) != storagePageSize || v.Next == "" {
		t.Fatal(v.Total, v.Archives, len(v.Rows), v.Next)
	}
	seen := map[string]bool{}
	for {
		for _, row := range v.Rows {
			if seen[row.ID] {
				t.Fatal("duplicate", row.ID)
			}
			seen[row.ID] = true
		}
		if v.Next == "" {
			break
		}
		u, e := url.Parse(v.Next)
		catMust(t, e)
		v, e = readStorageOverview(ctx, app.Roots, "episodes", u.Query().Get("after"), 0)
		catMust(t, e)
		if v.Total.Episodes != episodes || v.Archives != archives {
			t.Fatal(v.Total)
		}
	}
	if len(seen) != archives {
		t.Fatal("registry truncated", len(seen))
	}
}
