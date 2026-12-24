package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// closingClient answers without saying how long the file is.
func closingClient(mime string, raw []byte) HTTPClient {
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Request: req, ContentLength: -1, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
}

func privateFile(t *testing.T, r *archiveRoots, media, episode string) string {
	t.Helper()
	v, e := loadVerificationTarget(t.Context(), r.catalogue, testPodcastID, episode)
	catMust(t, e)
	return filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
}

func damagedMP3(t *testing.T) (healthy, damaged []byte) {
	healthy = madeMP3(t)
	at := mp3Frames(t, healthy)[100]
	return healthy, splice(healthy, at, at, []byte(strings.Repeat("foreign", 90))...)
}

// Only a complete version that passes every check can take the place of an
// original that the publisher delivered damaged. Everything else changes
// nothing and says why.
func TestDefectiveReplacementRefusedNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	defer r.Close()
	healthy, damaged := damagedMP3(t)
	j := ingestDamaged(t, r, media, "audio/mpeg", damaged)
	requirePrivateOriginal(t, r, j.id)
	examineStoredOriginal(ctx, r, j.id)
	path := privateFile(t, r, media, j.id)
	flac, e := os.ReadFile("testdata/media/audio.flac")
	catMust(t, e)
	for _, tc := range []struct {
		name, status string
		client       HTTPClient
		want         error
	}{
		{"same", "same-file", sizedClient("audio/mpeg", damaged), errReplacementSame},
		{"damaged differently", "not-healthy", sizedClient("audio/mpeg", append(append([]byte{}, damaged...), "more"...)), errMediaHeld},
		{"no audio", "not-healthy", sizedClient("audio/mpeg", []byte("<html>gone</html>")), errMediaHeld},
		{"other format", "other-format", sizedClient("audio/flac", flac), errReplacementFormat},
		{"other format, wrong type", "other-format", sizedClient("audio/mpeg", flac), errReplacementFormat},
		{"unproven", "incomplete-transfer", closingClient("audio/mpeg", healthy), errMediaLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, e := previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), tc.client, syntheticExchange, nil)
			if !errors.Is(e, tc.want) {
				t.Fatal(e)
			}
			if e = explainReplacement(r.catalogue, &p, e); e != nil || p.Status != tc.status || !strings.Contains(p.Note, "Nothing was changed") || p.Token != "" {
				t.Fatal(e, p)
			}
			repairBytes(t, path, damaged)
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "media_receipts", 1)
			if copyOutcomeOf(t, r, j.id) != copyReady {
				t.Fatal("repaired copy lost")
			}
		})
	}
	// A publisher that fails is not an answer about the file.
	gone := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return nil, errors.New("synthetic failure") })
	p, e := previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), gone, syntheticExchange, nil)
	if e == nil || explainReplacement(r.catalogue, &p, e) == nil {
		t.Fatal("failure explained away")
	}
	if _, e = previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "backup", localRepairAuthority(), nil, syntheticExchange, nil); !errors.Is(e, errSettings) {
		t.Fatal(e)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM upstream_retry`); return e }))

	// The owner can leave it, and nothing of the other version stays.
	p, e = previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), sizedClient("audio/mpeg", healthy), syntheticExchange, nil)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "media_receipts", 2)
	v, e := loadRepair(ctx, r.catalogue, p.Transaction)
	catMust(t, e)
	catMust(t, cancelRepairPreview(ctx, r, v))
	repairBytes(t, path, damaged)
	catalogueCount(t, r.catalogue, "media_receipts", 1)

	// A file that changed in the archive is for the exact repair first.
	catMust(t, os.WriteFile(path, damaged[:1000], 0600))
	if _, e = previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), sizedClient("audio/mpeg", healthy), syntheticExchange, nil); !errors.Is(e, errRepairHeld) {
		t.Fatal(e)
	}
}

// The healthy version becomes the same episode, wherever an interruption comes.
// There is always one complete file, and the warning goes with the damage.
func TestDefectiveReplacementNative(t *testing.T) {
	healthy, damaged := damagedMP3(t)
	for _, step := range []string{"", "after-repair-approval", "before-repair-exchange", "after-repair-exchange", "after-repair-directory-sync", "after-repair-exchanged-commit", "before-repair-history", "after-repair-history", "after-repair-stage-unlink"} {
		t.Run("step "+step, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			j := ingestDamaged(t, r, media, "audio/mpeg", damaged)
			examineStoredOriginal(ctx, r, j.id)
			path := privateFile(t, r, media, j.id)
			feed := func(r *archiveRoots) (rssNativeItem, []byte) {
				g := newRSSNativeTLS(t, r)
				manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
				g.action(t, "/settings/distribution", "enable", "", 303)
				g.action(t, manage, "enable", "", 303)
				cred := g.action(t, manage, "create", "", 200)
				item := g.feed(t, testPodcastID, cred, 1).Channel.Items[0]
				code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
				if code != 200 {
					t.Fatal(code)
				}
				return rssNativeItem{item.GUID.Value, item.Description}, body
			}
			var before rssNativeItem
			if step == "" {
				before, _ = feed(r)
				if !strings.Contains(before.notes, "may be missing or silent") {
					t.Fatal("no warning", before)
				}
			}
			p, e := previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), sizedClient("audio/mpeg", healthy), syntheticExchange, nil)
			catMust(t, e)
			if p.Mode != repairDefective || p.Candidate != catalogueDigest(healthy) || p.Observed != catalogueDigest(damaged) {
				t.Fatal(p)
			}
			repairBytes(t, path, damaged)
			fault := errors.New("synthetic interruption")
			e = confirmExactRepair(ctx, r, testPodcastID, j.id, p.Transaction, p.Token, p.Mode, syntheticExchange, func(s string) error {
				if s == step {
					return fault
				}
				return nil
			})
			if step == "" {
				catMust(t, e)
			} else if !errors.Is(e, fault) {
				t.Fatal("fault not reached", e)
			}
			if stored, e := os.ReadFile(path); e != nil || !bytes.Equal(stored, damaged) && !bytes.Equal(stored, healthy) {
				t.Fatal("no complete file", e)
			}
			if step != "" {
				catMust(t, r.Close())
				r, e = acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				e = recoverRepairWithQualification(ctx, r, p.Transaction, syntheticExchange)
				if !errors.Is(e, sql.ErrNoRows) {
					catMust(t, e)
				}
				repairBytes(t, privateFile(t, r, media, j.id), healthy)
				if sweepOnce(t, r) != 1 {
					t.Fatal("not examined after the restart")
				}
			} else {
				finishReplacement(ctx, r, j.id, p.Mode)
			}
			defer r.Close()
			target, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if target.protected || target.hash != catalogueDigest(healthy) {
				t.Fatal("healthy version not published", target.protected)
			}
			repairBytes(t, filepath.Join(media, "Example", target.name), healthy)
			repairAbsent(t, path)
			for table, n := range map[string]int{"intents": 0, "repair_history": 1, "delivery_copies": 0, "protected_originals": 0, "media_receipts": 1} {
				catalogueCount(t, r.catalogue, table, n)
			}
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var n int
				if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes e JOIN media_receipts m ON m.episode_id=e.episode_id AND m.sha256=e.final_sha256 JOIN repair_history h ON h.episode_id=e.episode_id AND h.candidate_sha256=e.final_sha256 WHERE h.previous_sha256=? AND h.damaged_sha256=h.previous_sha256 AND h.mode='replacement'`, catalogueDigest(damaged)).Scan(&n); e != nil || n != 1 {
					t.Fatal("history", n, e)
				}
				return nil
			}))
			if step != "" {
				return
			}
			after, body := feed(r)
			if after.guid != before.guid || after.notes != "" || !bytes.Equal(body, healthy) {
				t.Fatal("feed after the replacement", before, after)
			}
			// A healthy original is not replaced this way.
			if _, e = previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), sizedClient("audio/mpeg", madeMP3(t)), syntheticExchange, nil); !errors.Is(e, errRepairHeld) {
				t.Fatal(e)
			}
		})
	}
}

// The owner finds the choice on the episode page, and is told why a version
// can't be used.
func TestDefectiveReplacementPagesNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	defer r.Close()
	healthy, damaged := damagedMP3(t)
	j := ingestDamaged(t, r, media, "audio/mpeg", damaged)
	examineStoredOriginal(ctx, r, j.id)
	offered := damaged
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), Client: fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return sizedClient("audio/mpeg", offered).Do(req)
	})}
	app.scheduler = newScheduler(ctx, app)
	gate := testGate(t, app)
	session := sessionFor(t, gate)
	h := gate.middleware(app.routes())
	page := func(path string, want bool, text string) {
		t.Helper()
		req := protectedRequest("GET", path, nil)
		req.AddCookie(session.cookie)
		if w := request(h, req); w.Code != 200 || strings.Contains(w.Body.String(), text) != want {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
	scope := "/podcasts/" + publicID(testPodcastID) + "/repair/" + j.id
	run := func(action string, v url.Values) string {
		t.Helper()
		w := request(h, postRequest(scope+"/"+action, session, v))
		if w.Code != 303 {
			t.Fatal(action, w.Code, w.Body.String())
		}
		job, ok := app.scheduler.pop()
		if !ok {
			t.Fatal("no job")
		}
		app.scheduler.runJob(job)
		if _, state, _ := app.scheduler.repairView(job.id); state != "complete" {
			t.Fatal(action, state)
		}
		return job.id
	}
	episode := "/podcasts/" + publicID(testPodcastID) + "/episode/" + j.id
	page(episode, true, "Look for a healthy version")
	page(scope, true, "Look for a healthy version")
	defective := url.Values{"mode": {repairDefective}, "source": {"upstream"}}
	if w := request(h, postRequest(scope+"/plan", session, url.Values{"mode": {repairDefective}, "source": {"backup"}})); w.Code != 400 {
		t.Fatal(w.Code)
	}
	preview := run("preview", url.Values{"job": {run("plan", defective)}})
	page("/jobs/"+preview, true, "still offers exactly the same file")
	page("/jobs/"+preview, false, "Replace the file")
	offered = healthy
	preview = run("preview", url.Values{"job": {run("plan", defective)}})
	page("/jobs/"+preview, true, "Replace the file")
	run("confirm", url.Values{"job": {preview}, "mode": {repairDefective}, "confirm": {"yes"}})
	page(episode, false, "Look for a healthy version")
	page(scope, false, "Look for a healthy version")
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("not moved to the podcast folder")
	}
	repairBytes(t, filepath.Join(media, "Example", v.name), healthy)
	page("/jobs/"+run("plan", defective), true, "The stored file passed every check")
}

type rssNativeItem struct{ guid, notes string }

// An approval that runs out leaves the archive as it was.
func TestDefectiveReplacementExpiresNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	defer r.Close()
	healthy, damaged := damagedMP3(t)
	j := ingestDamaged(t, r, media, "audio/mpeg", damaged)
	path := privateFile(t, r, media, j.id)
	_, e := previewRepair(ctx, r, testPodcastID, j.id, "", repairDefective, "upstream", localRepairAuthority(), sizedClient("audio/mpeg", healthy), syntheticExchange, nil)
	catMust(t, e)
	catMust(t, expireRepairPreviews(ctx, r, time.Now().Add(repairPreviewLifetime+time.Minute)))
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "media_receipts", 1)
	repairBytes(t, path, damaged)
}

// The warning takes the form of the notes it is put in front of.
func TestNotesWarning(t *testing.T) {
	var none *deliveryCopy
	if none.notesWarning() != "" || (&deliveryCopy{}).notesWarning() != "" {
		t.Fatal("warning without missing audio")
	}
	w := (&deliveryCopy{lost: 11_901}).notesWarning()
	if !strings.Contains(w, "about 12.0 seconds") {
		t.Fatal(w)
	}
	cases := map[string]string{"": w}
	for _, plain := range []string{"Plain", "3 < 5 > 2", "Under 5 (<5)", "I <3 this", "Mail <host@example.com>", "See <https://example.com/a>", "a<b", "<Name>"} {
		cases[plain] = w + "\n\n" + plain
	}
	for _, rich := range []string{"<p>Rich</p>", "One<br>two", "One<BR/>two", "One<br />two", `See <a href="https://example.com/?a=1">this</a>, 3 < 5`, "Some <strong>bold</strong> text", "<ul>\n<li>One</li></ul>"} {
		cases[rich] = "<p>" + w + "</p>\n" + rich
	}
	for notes, want := range cases {
		if got := withNotesWarning(w, notes); got != want {
			t.Error(got)
		}
		if withNotesWarning("", notes) != notes {
			t.Error("notes changed")
		}
	}
}
