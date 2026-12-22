package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func localFixtureCommand(t *testing.T, cfg Config, req localRequest) ([]byte, error) {
	t.Helper()
	b, e := json.Marshal(req)
	catMust(t, e)
	var out bytes.Buffer
	e = runLocalWithMount(cfg, false, bytes.NewReader(b), &out, false)
	return out.Bytes(), e
}

func TestOfflineVerifyNeverRecoversPublication(t *testing.T) {
	ctx := t.Context()
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged=%t", damaged), func(t *testing.T) {
			r, cfg, backup, path, original := missingRepairFixture(t)
			var old []byte
			mode := "missing-exact"
			qualify := exchangeQualification(qualifiedRepairExchange)
			if damaged {
				mode = "damaged-exact"
				qualify = syntheticExchange
				old = []byte("synthetic damaged bytes")
				catMust(t, os.WriteFile(path, old, 0640))
			}
			p, e := previewExactRepair(ctx, r, testPodcastID, testEpisodeID, backup, mode, qualify, nil)
			catMust(t, e)
			// An unrelated unknown path must not become an inventory claim.
			unknown := filepath.Join(cfg.MediaDir, "Example", "unknown-fixture.mp3")
			catMust(t, os.WriteFile(unknown, []byte("unknown"), 0640))
			var claims int
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT count(*) FROM path_claims`).Scan(&claims)
			}))
			fault := errors.New("synthetic stop after approval")
			e = confirmExactRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, p.Mode, qualify, func(step string) error {
				if step == "after-repair-approval" {
					return fault
				}
				return nil
			})
			if !errors.Is(e, fault) {
				t.Fatal(e)
			}
			catMust(t, r.Close())
			stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, p.Transaction+".mp3")
			for range 2 {
				out, e := localFixtureCommand(t, cfg, localRequest{Action: "verify", Archive: publicID(testPodcastID), Episode: testEpisodeID})
				catMust(t, e)
				if !bytes.Contains(out, []byte(`"status":"ambiguous"`)) {
					t.Fatalf("unexpected observation %s", out)
				}
				if damaged {
					repairBytes(t, path, old)
				} else {
					repairAbsent(t, path)
				}
				repairBytes(t, stage, original)
				repairBytes(t, unknown, []byte("unknown"))
				r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				v, e := loadRepair(ctx, r.catalogue, p.Transaction)
				catMust(t, e)
				if v.phase != "repair_approved" || v.hold != "" || v.expected != catalogueDigest(original) {
					t.Fatal("verification changed approved intent")
				}
				catalogueCount(t, r.catalogue, "repair_history", 0)
				catalogueCount(t, r.catalogue, "path_claims", claims)
				catMust(t, r.Close())
			}
			r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer r.Close()
			if damaged {
				catMust(t, recoverRepairWithQualification(ctx, r, p.Transaction, syntheticExchange))
			} else {
				catMust(t, recoverAcquisitions(ctx, r))
			}
			repairBytes(t, path, original)
			catalogueCount(t, r.catalogue, "repair_history", 1)
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
	t.Run("pending acquisition and journal", func(t *testing.T) {
		r, config, media := syntheticArchive(t)
		cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
		id := seedAcquisition(t, r, media)
		data := syntheticPrepared(t, r, id)
		catMust(t, r.Close())
		final := filepath.Join(media, "Example", testFinalName)
		if _, e := localFixtureCommand(t, cfg, localRequest{Action: "verify", Archive: publicID(testPodcastID), Episode: testEpisodeID}); e == nil {
			t.Fatal("unarchived target verified")
		}
		repairAbsent(t, final)
		journal := filepath.Join(config, catalogueName+"-journal")
		raw := []byte("synthetic remaining journal")
		catMust(t, os.WriteFile(journal, raw, 0600))
		if _, e := localFixtureCommand(t, cfg, localRequest{Action: "verify", Archive: publicID(testPodcastID)}); e == nil {
			t.Fatal("journal admitted")
		}
		repairBytes(t, journal, raw)
		repairAbsent(t, final)
		catMust(t, os.Remove(journal))
		r, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		defer r.Close()
		catalogueCount(t, r.catalogue, "intents", 1)
		catMust(t, recoverAcquisitions(ctx, r))
		repairBytes(t, final, data)
	})
}

// A deliberately truncated body still records the full declared length.
func truncatedRepairClient(t *testing.T, locator string, raw []byte) HTTPClient {
	t.Helper()
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != locator {
			t.Fatal("unexpected locator")
		}
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw[:len(raw)/2]))}, nil
	})
}

type cancelAfterRead struct {
	raw    []byte
	cancel context.CancelFunc
	read   bool
}

func (r *cancelAfterRead) Read(p []byte) (int, error) {
	if r.read {
		return 0, context.Canceled
	}
	r.read = true
	n := copy(p, r.raw[:len(r.raw)/2])
	r.cancel()
	return n, nil
}

func TestFailedRepairPreviewsReleaseReservations(t *testing.T) {
	ctx := t.Context()
	r, cfg, episode, path, raw, final, item := upstreamRepairFixture(t)
	// Add two independently acquired episodes in the same current accepted feed.
	more := []RSSItem{item}
	for i := 1; i <= 2; i++ {
		x := sampleItem(fmt.Sprintf("synthetic-retry-%d", i), fmt.Sprintf("Synthetic retry %d", i), "Tue, 06 Jan 2026 00:00:00 GMT", fmt.Sprintf("https://example.invalid/retry-%d", i))
		x.Enclosure.Length = fmt.Sprint(len(raw))
		more = append(more, x)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(more...)))
	ids := []string{episode}
	paths := []string{path}
	locators := []string{item.Enclosure.URL}
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, repairFixtureClient(t, j.ep.EnclosureURL, raw), j))
		var name string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
		}))
		p := filepath.Join(cfg.MediaDir, "Example", name)
		catMust(t, os.Remove(p))
		ids = append(ids, j.id)
		paths = append(paths, p)
		locators = append(locators, j.ep.EnclosureURL)
	}
	check := func() {
		t.Helper()
		if r.catalogue.recoveryRequired() {
			t.Fatal("ordinary failure poisoned catalogue")
		}
		catalogueCount(t, r.catalogue, "intents", 0)
		catalogueCount(t, r.catalogue, "repair_history", 0)
		entries, e := os.ReadDir(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging))
		catMust(t, e)
		if len(entries) != 0 {
			t.Fatal("scratch remains")
		}
		for _, p := range paths {
			repairAbsent(t, p)
		}
	}
	preview := func(ctx context.Context, ep string, c HTTPClient) (repairReport, error) {
		return previewRepair(ctx, r, testPodcastID, ep, "", "missing-exact", "upstream", localRepairAuthority(), c, qualifiedRepairExchange, nil)
	}
	for i := 0; i < 2; i++ {
		if _, e := preview(ctx, ids[i], truncatedRepairClient(t, locators[i], raw)); !errors.Is(e, errBodyRead) {
			t.Fatalf("truncation: %v", e)
		}
		check()
		// The same subscription is now subject to its durable media retry
		// deadline. Prove refusal before advancing synthetic time so each
		// subsequent case still exercises an actual transfer and cleanup.
		if _, e := preview(ctx, ids[i], truncatedRepairClient(t, locators[i], raw)); !errors.Is(e, errUpstreamDeferred) {
			t.Fatalf("expected retry deferral: %v", e)
		}
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE upstream_retry SET retry_at=? WHERE podcast_id=?`, time.Now().Add(-time.Minute).UnixMilli(), testPodcastID)
			return e
		}))
	}
	// Cancellation occurs after the recorded raw file has been created.
	cc, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelClient := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(&cancelAfterRead{raw: raw, cancel: cancel})}, nil
	})
	if _, e := preview(cc, ids[0], cancelClient); e == nil || cc.Err() == nil {
		t.Fatal("cancelled preparation succeeded")
	}
	check()
	// Corrupt the MPEG frame header. Tag output has already been written
	// when the frame-sequence validator rejects it.
	bad := append([]byte(nil), raw...)
	bad[0] = 0
	if _, e := preview(ctx, ids[1], repairFixtureClient(t, locators[1], bad)); !errors.Is(e, errMediaHeld) {
		t.Fatalf("bad media result: %v", e)
	}
	check()
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	check()
	// Near-cap admission through the shared device ledger, without allocating
	// physical multi-GiB files. Reserve enough in a concurrent synthetic job
	// to deny both repair and acquisition before either starts new work.
	avail, _, e := availableDisk(r.media)
	catMust(t, e)
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(r.media.Fd()), &st))
	capacity := avail + max(maxEpisodeBytes, avail/10+1)
	release, e := sharedDisk.reserveDevice(uint64(st.Dev), func() (int64, int64, error) { return capacity, capacity, nil }, avail)
	catMust(t, e)
	results := make(chan error, 2)
	blockedClient := fixtureHTTP(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected network work") })
	// Both operations must reach the disk ledger. Recording a confirmed
	// denial now takes a short checked catalogue write; do not let an
	// unrelated try-lock refusal mask the repair's pressure admission.
	pressureCtx, cancelPressure := context.WithTimeout(ctx, 4*time.Second)
	defer cancelPressure()
	pressureCtx = context.WithValue(pressureCtx, catalogueQueuedContext{}, true)
	go func() { _, e := preview(pressureCtx, ids[2], blockedClient); results <- e }()
	go func() {
		done, e := reserveCatalogueJob(t.Context(), r)
		if done != nil {
			done()
		}
		results <- e
	}()
	for range 2 {
		select {
		case e := <-results:
			if !errors.Is(e, errBudget) {
				release()
				t.Fatalf("pressure admission %v", e)
			}
		case <-time.After(5 * time.Second):
			release()
			t.Fatal("admission blocked")
		}
	}
	release()
	check()
	// Two actual prepared previews consume the durable global slots and the
	// complete candidate reservation. A third must not initiate a download.
	p0, e := preview(ctx, ids[0], repairFixtureClient(t, locators[0], raw))
	catMust(t, e)
	p1, e := preview(ctx, ids[1], repairFixtureClient(t, locators[1], raw))
	catMust(t, e)
	if _, e = preview(ctx, ids[2], blockedClient); !errors.Is(e, errBudget) {
		t.Fatalf("third preview: %v", e)
	}
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		var n int
		var reserved int64
		if e := c.QueryRowContext(ctx, `SELECT count(*),sum(reserved_bytes) FROM intents WHERE kind='repair'`).Scan(&n, &reserved); e != nil {
			return e
		}
		if n != 2 || reserved != maxRepairReservationBytes {
			return errors.New("wrong durable budget")
		}
		return nil
	}))
	// Both previews encounter a temporary loss of their exact private name.
	// Keep their bytes and journals; neither may reserve a future transfer slot.
	for _, p := range []repairReport{p0, p1} {
		v, e := loadRepair(ctx, r.catalogue, p.Transaction)
		catMust(t, e)
		stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, v.stage)
		catMust(t, os.Rename(stage, stage+".saved"))
		catMust(t, reconcileJournal(ctx, r, p.Transaction))
		v, e = loadRepair(ctx, r.catalogue, p.Transaction)
		catMust(t, e)
		if v.hold == "" {
			t.Fatal("missing candidate not held")
		}
	}
	third, e := preview(ctx, ids[2], repairFixtureClient(t, locators[2], raw))
	catMust(t, e)
	for _, p := range []repairReport{p0, p1} {
		v, e := loadRepair(ctx, r.catalogue, p.Transaction)
		catMust(t, e)
		stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, v.stage)
		catMust(t, os.Rename(stage+".saved", stage))
		catMust(t, reconcileJournal(ctx, r, p.Transaction))
	}
	v3, e := loadRepair(ctx, r.catalogue, third.Transaction)
	catMust(t, e)
	catMust(t, cancelRepairPreview(ctx, r, v3))
	catMust(t, reconcileJournal(ctx, r, p1.Transaction))
	for _, p := range []repairReport{p0, p1} {
		v, e := loadRepair(ctx, r.catalogue, p.Transaction)
		catMust(t, e)
		catMust(t, cancelRepairPreview(ctx, r, v))
	}
	check()
	p, e := preview(ctx, ids[2], repairFixtureClient(t, locators[2], raw))
	catMust(t, e)
	v, e := loadRepair(ctx, r.catalogue, p.Transaction)
	catMust(t, e)
	catMust(t, cancelRepairPreview(ctx, r, v))
	check()
	// Original episode remains independently repairable too.
	p, e = preview(ctx, ids[0], repairFixtureClient(t, locators[0], raw))
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, ids[0], p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, final)
}

func TestRepairCancellationRestartEvidence(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"after-cancel-approval", "after-cancel-stage-unlink", "after-cancel-sync", "changed-bytes", "foreign-inode", "alias"} {
		t.Run(scenario, func(t *testing.T) {
			r, cfg, backup, path, data := missingRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			v, e := loadRepair(ctx, r.catalogue, p.Transaction)
			catMust(t, e)
			step := scenario
			if step == "changed-bytes" || step == "foreign-inode" || step == "alias" {
				step = "after-cancel-approval"
			}
			fault := errors.New("synthetic cancel interruption")
			e = beginRepairCancellation(ctx, r, v, false, func(s string) error {
				if s == step {
					return fault
				}
				return nil
			})
			if !errors.Is(e, fault) {
				t.Fatal(e)
			}
			catMust(t, r.Close())
			name := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, p.Transaction+".mp3")
			want := data
			held := false
			switch scenario {
			case "changed-bytes":
				want = append([]byte(nil), data...)
				want[0] ^= 1
				catMust(t, os.WriteFile(name, want, 0640))
				held = true
			case "foreign-inode":
				catMust(t, os.Rename(name, name+".foreign"))
				catMust(t, os.WriteFile(name, data, 0640))
				held = true
			case "alias":
				catMust(t, os.Link(name, name+".alias"))
				held = true
			}
			for range 2 {
				r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				repairAbsent(t, path)
				catalogueCount(t, r.catalogue, "repair_history", 0)
				if held {
					catalogueCount(t, r.catalogue, "intents", 1)
					v, e = loadRepair(ctx, r.catalogue, p.Transaction)
					catMust(t, e)
					if v.hold == "" {
						t.Fatal("missing hold")
					}
					repairBytes(t, name, want)
				} else {
					catalogueCount(t, r.catalogue, "intents", 0)
					repairAbsent(t, name)
				}
				catMust(t, r.Close())
			}
		})
	}
}

func TestCatalogueEpisodeContinuationAndEligibility(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	const n = 1105
	missingID := fmt.Sprintf("%032x", 100+n-3)
	damagedID := fmt.Sprintf("%032x", 100+n-2)
	largeID := fmt.Sprintf("%032x", 100+n-1)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=? WHERE podcast_id=?`, n+3, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET phase='skipped' WHERE episode_id=?`, testEpisodeID); e != nil {
			return e
		}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("%032x", 100+i)
			name := fmt.Sprintf("synthetic-%d.mp3", i)
			var date any = int64(1767225600000)
			status := "unknown"
			size := int64(1)
			if i >= n-3 {
				date = nil
			}
			if id == missingID {
				status = "missing"
			}
			if id == damagedID {
				status = "mismatch"
			}
			if id == largeID {
				size = verificationPassBytes + 1
			}
			hash := catalogueDigest([]byte("a"))
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,format,final_size,final_sha256,hash_origin,verification_status) VALUES(?,?,1767225600000,'guid',?,?,?,?,'archived',?,'mp3',?,?,'acquired_final',?)`, id, testPodcastID, id, "Synthetic episode", "Synthetic episode", date, i+2, size, hash, status); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, testPodcastID, name, foldName(name), claimStem(name), id); e != nil {
				return e
			}
		}
		return nil
	}))
	first, e := summarizeCataloguePage(ctx, r.catalogue, testPodcastID, true, "")
	catMust(t, e)
	if len(first.rows) != episodePageSize || first.next == "" {
		t.Fatal("missing continuation")
	}
	ids := map[string]bool{}
	page := first
	var cursor, tailCursor, prior string
	for {
		for _, v := range page.rows {
			if v.ID == "" {
				continue
			}
			if ids[v.ID] {
				t.Fatal("duplicate")
			}
			ids[v.ID] = true
		}
		if page.next == "" {
			tailCursor = cursor
			break
		}
		prior, cursor = cursor, page.next
		page, e = summarizeCataloguePage(ctx, r.catalogue, testPodcastID, true, cursor)
		catMust(t, e)
		if page.previous != prior {
			t.Fatal("wrong previous cursor")
		}
	}
	if len(page.rows) != 6 || len(ids) != n || !ids[missingID] || !ids[damagedID] || !ids[largeID] {
		t.Fatal("missing archived target or incorrect page size")
	}
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	session := sessionFor(t, g)
	h := g.middleware(app.routes())
	scope := "/podcasts/" + publicID(testPodcastID)
	w := request(h, protectedRequest("GET", scope+"/episodes/after/"+tailCursor, nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, fmt.Sprintf("6 of %d<", n+1)) || !strings.Contains(body, scope+"/episodes/after/"+page.previous+"#episodes") || strings.Contains(body, "Older episodes") {
		t.Fatal("incorrect page count or navigation")
	}
	for _, id := range []string{missingID, damagedID, largeID} {
		if !strings.Contains(body, scope+"/episode/"+id) || strings.Contains(body, scope+"/repair/"+id) != (id != largeID) {
			t.Fatal("old episodes or their repairs not linked")
		}
		episode := request(h, protectedRequest("GET", scope+"/episode/"+id, nil)).Body.String()
		if !strings.Contains(episode, `name="episode" value="`+id+`"`) || !strings.Contains(episode, scope+"/repair/"+id) {
			t.Fatal("old controls not rendered")
		}
	}
	if w := request(h, postRequest(scope+"/verify", session, url.Values{"episode": {largeID}})); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if w := request(h, protectedRequest("GET", scope+"/episodes/after/"+strings.Repeat("f", 32), nil)); w.Code != 400 {
		t.Fatal("unknown cursor accepted", w.Code)
	}
	var out bytes.Buffer
	catMust(t, runCatalogueLocal(ctx, r, nil, localRequest{Action: "show", Archive: publicID(testPodcastID), After: tailCursor}, nil, &out))
	var local localSummary
	catMust(t, json.Unmarshal(out.Bytes(), &local))
	if len(local.Episodes) != 6 || local.Next != "" {
		t.Fatal("headless continuation wrong")
	}
	check := func(a archiveStatus, held bool) {
		t.Helper()
		if a.Total != n+1 || a.Owned != n || a.Eligible != n || a.SelectionSkipped != 1 || a.Verified+a.Unchecked+a.Stale+a.Pending+a.Missing+a.Damaged+a.Unreadable+a.Ambiguous+a.Held+a.Skipped != a.Total {
			t.Fatalf("count invariants: %+v", a)
		}
		if held && (a.Skipped != 0 || a.Held != n-1) {
			t.Fatalf("hold precedence: %+v", a)
		}
	}
	check(first.integrity, false)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET held_reason='synthetic-hold' WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	s, e := summarizeCatalogue(ctx, r.catalogue, testPodcastID, false)
	catMust(t, e)
	check(s.integrity, true)
}

func TestPartialRepairCancelRestartAndCopiedHold(t *testing.T) {
	ctx := t.Context()
	r, cfg, episode, path, raw, _, item := upstreamRepairFixture(t)
	injected := errors.New("synthetic stop")
	_, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, func(s string) error {
		if s == "before-tag-readback" {
			return injected
		}
		return nil
	})
	if !errors.Is(e, injected) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	var id string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT txn_id FROM intents WHERE kind='repair'`).Scan(&id)
	}))
	v, e := loadRepair(ctx, r.catalogue, id)
	catMust(t, e)
	if v.rawID.inode == "" || v.stageID.inode == "" || v.hash != "" {
		t.Fatal("fixture lacks recorded raw and partial stage")
	}
	// A copied cleanup intent must not inherit physical cleanup authority.
	e = beginRepairCancellation(ctx, r, v, true, func(s string) error {
		if s == "after-cancel-approval" {
			return injected
		}
		return nil
	})
	if !errors.Is(e, injected) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "cancel-snapshot"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		clone, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, clone))
		held, e := loadRepair(ctx, clone.catalogue, id)
		catMust(t, e)
		if held.hold != "restored-identity-unverified" {
			t.Fatal("copied cancel authority not held")
		}
		stage := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, id+".mp3")
		if _, e = os.Stat(stage); e != nil {
			t.Fatal("copied stage lost", e)
		}
		repairBytes(t, filepath.Join(target.MediaDir, archivePrivate, archiveStaging, id+".raw"), raw)
		catMust(t, clone.Close())
	}
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	v, e = loadRepair(ctx, r.catalogue, id)
	catMust(t, e)
	e = finishRepairCancellation(ctx, r, v, func(s string) error {
		if s == "after-cancel-raw-unlink" {
			return injected
		}
		return nil
	})
	if !errors.Is(e, injected) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	for range 2 {
		r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, r))
		catalogueCount(t, r.catalogue, "intents", 0)
		catalogueCount(t, r.catalogue, "repair_history", 0)
		repairAbsent(t, path)
		repairAbsent(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, id+".mp3"))
		repairAbsent(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, id+".raw"))
		catMust(t, r.Close())
	}
}
