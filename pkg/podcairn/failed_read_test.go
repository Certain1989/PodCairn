package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// lostFile makes reads of all open handles of a file fail. Unlike unreadable,
// it reports no change of the file.
func lostFile(path string) (n int) {
	open, _ := os.ReadDir("/proc/self/fd")
	for _, x := range open {
		if name, _ := os.Readlink("/proc/self/fd/" + x.Name()); name != path {
			continue
		}
		fd, _ := strconv.Atoi(x.Name())
		handle, e := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if e == nil && unix.Dup3(handle, fd, unix.O_CLOEXEC) == nil {
			n++
		}
		_ = unix.Close(handle)
	}
	return n
}

// failsAt lets one read fail, like a disk for a moment.
type failsAt struct {
	io.ReaderAt
	reads, at int
}

func (f *failsAt) ReadAt(b []byte, at int64) (int, error) {
	f.reads++
	if f.reads == f.at {
		return 0, unix.EIO
	}
	return f.ReaderAt.ReadAt(b, at)
}

// Whichever read fails, the examination of audio has no result, neither a good
// one nor a refusal.
func TestFailedReadOfAudioHasNoResultNative(t *testing.T) {
	files, e := filepath.Glob("testdata/media/*")
	catMust(t, e)
	for _, path := range files {
		if strings.Contains(path, ".jpg") || strings.Contains(path, ".png") {
			continue
		}
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, e := os.ReadFile(path)
			catMust(t, e)
			if strings.HasSuffix(path, ".b64") {
				raw, e = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
				catMust(t, e)
			}
			check := func(at int) (int, error) {
				src := &failsAt{ReaderAt: strings.NewReader(string(raw)), at: at}
				_, e := inspectCatalogueMedia(t.Context(), src, int64(len(raw)), mediaGeneric, catalogueJob{})
				return src.reads, e
			}
			reads, whole := check(0)
			if reads == 0 || errors.Is(whole, errInspectionUncertain) {
				t.Fatal(reads, whole)
			}
			for at := 1; at <= reads; at += 1 + reads/200 {
				if _, e := check(at); !errors.Is(e, errInspectionUncertain) {
					t.Fatalf("read %d of %d: %v", at, reads, e)
				}
			}
		})
	}
}

// Nor has the examination of an extra that was just downloaded.
func TestFailedReadAfterDownloadIsNoVerdictNative(t *testing.T) {
	long := strings.Repeat("Synthetic line\n", int(maxCompanionBytes)/15+1)
	for _, c := range []struct{ kind, mime, body string }{
		{transcriptKind, "text/plain", "Synthetic"},
		{transcriptKind, "text/plain; charset=utf-16", "\xff\xfeS\x00"},
		{transcriptKind, "text/plain", long},
		{chaptersKind, "application/json+chapters", `{"version":"1.2.0","chapters":[]}`},
		{chaptersKind, "application/json+chapters", long},
		{artworkKind, "image/png", "\x89PNG\r\n\x1a\n"},
		{wavPackCorrectionKind, "audio/x-wavpack-correction", "wvpk" + long},
	} {
		t.Run(c.kind, func(t *testing.T) {
			dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "files")))
			catMust(t, e)
			defer dir.Close()
			catMust(t, os.WriteFile(filepath.Join(dir.Name(), "extra"), []byte(c.body), 0600))
			f, e := inspectIntentFile(dir, "extra")
			catMust(t, e)
			defer f.close()
			unreadable(t, f.file)
			e = qualifyCompanionFileOriginal(t.Context(), f, c.kind, c.mime)
			if !errors.Is(e, errInspectionUncertain) || notificationActualFailure(e) {
				t.Fatal("a verdict without reading:", e)
			}
		})
	}
}

// A check that goes on after its request ended doesn't remember a failed read as
// a refusal either.
func TestFailedReadAfterRequestIsNoVerdictNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.restart(time.Hour)
	d := v.g.delivery
	item, e := d.episode(t.Context(), v.id, v.episode())
	catMust(t, e)
	f, e := d.open(t.Context(), v.id, item)
	catMust(t, e)
	defer f.close()
	catMust(t, d.verify(t.Context(), f, item.hash))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var lost atomic.Int64
	path := filepath.Join(v.media, item.folder, item.name)
	calls := 0 // the request, then the work it left behind
	probe := func(what string) {
		if what != "recording" {
			return
		}
		if calls++; calls == 1 {
			<-ctx.Done()
		} else {
			lost.Store(int64(lostFile(path)))
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	if _, e = d.archiveProof(ctx, f, item); !errors.Is(e, errRSSProofIncomplete) {
		t.Fatal("not handed over:", e)
	}
	d.proofDone.Wait()
	faultProbe.Store(nil)
	if lost.Load() == 0 {
		t.Fatal("no read failed")
	}
	again, e := d.open(t.Context(), v.id, item)
	catMust(t, e)
	defer again.close()
	catMust(t, d.verify(t.Context(), again, item.hash))
	if allowed, e := d.archiveProof(t.Context(), again, item); !allowed || e != nil {
		t.Fatal("the failure was remembered:", allowed, e)
	}
}

// The result for a picture is kept for its digest, so not from a file that was
// changed after the digest was checked.
func TestChangedPictureIsNotRememberedNative(t *testing.T) {
	v := newCheckedArchive(t)
	dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "files")))
	catMust(t, e)
	defer dir.Close()
	raw, e := os.ReadFile("testdata/media/ordinary-artwork.jpg.b64")
	catMust(t, e)
	picture, e := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	catMust(t, e)
	path, hash := filepath.Join(dir.Name(), "picture"), catalogueDigest(picture)
	catMust(t, os.WriteFile(path, picture, 0600))
	for _, changed := range []bool{true, false} {
		f, e := inspectIntentFile(dir, "picture")
		catMust(t, e)
		if changed {
			time.Sleep(20 * time.Millisecond) // file times are coarse
			catMust(t, os.WriteFile(path, make([]byte, len(picture)), 0600))
		}
		ctx := v.r.withPictureResults(t.Context(), v.id)
		e = servablePicture(ctx, f, hash)
		f.close()
		found, _ := pictureResultsOf(ctx).find(hash)
		if errors.Is(e, errInspectionUncertain) != changed || !changed && e != nil || found[pictureServable].Valid == changed {
			t.Fatal(changed, e, found)
		}
		catMust(t, os.WriteFile(path, picture, 0600))
	}
}

// A recording that a request can't look at is not refused, and what is known
// about it stays. A refusal ends it for every feed.
func TestRequestTellsRefusedFromUnreadNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, d := v.episode(), v.g.delivery
	item, e := d.episode(t.Context(), v.id, id)
	catMust(t, e)
	folder := filepath.Join(v.media, item.folder)
	path := filepath.Join(folder, item.name)
	get := func() int {
		code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+"/media/"+id, v.credential, nil, nil)
		return code
	}
	if code := get(); code != http.StatusOK {
		t.Fatal(code)
	}
	before := v.use()
	old := before.stored[id]
	for _, c := range []struct {
		path     string
		mode     os.FileMode
		code     int
		rejected bool
	}{
		{folder, 0, http.StatusServiceUnavailable, false},
		{path, 0, http.StatusServiceUnavailable, false},
		{path, 0666, http.StatusNotFound, true},
	} {
		info, e := os.Stat(c.path)
		catMust(t, e)
		catMust(t, os.Chmod(c.path, c.mode))
		code := get()
		catMust(t, os.Chmod(c.path, info.Mode()))
		look, _ := d.looks.get(id)
		if code != c.code || look.rejected != c.rejected || c.rejected && before.uses(id, old) {
			t.Fatal(c.path, c.mode, code, look.rejected)
		}
	}
}

// An extra that becomes unsafe while it is checked ends for every feed.
func TestExtraUnsafeMeanwhileEndsForEveryFeedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	var id string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN companion_assets ON asset_id=object_id WHERE kind='transcript' LIMIT 1`).Scan(&id)
	}))
	before, d := v.use(), v.g.delivery
	old := before.stored[id]
	p, e := d.openCompanionFilePresentation(t.Context(), v.r, v.id, id, nil)
	catMust(t, e)
	defer p.f.close()
	catMust(t, os.Chmod(filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id)), 0666))
	if _, _, e = d.qualifyCompanionFile(t.Context(), p, io.Discard, ""); !errors.Is(e, errFileChanged) {
		t.Fatal("not refused:", e)
	}
	if look, _ := d.looks.get(id); !look.rejected || before.uses(id, old) {
		t.Fatal("an earlier feed still uses it")
	}
}

// That the original can't be read doesn't mean that it can't be repaired.
func TestFailedReadIsNoRepairResultNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	item, e := v.g.delivery.episode(t.Context(), v.id, v.episode())
	catMust(t, e)
	for _, fails := range []bool{false, true} {
		f, e := v.g.delivery.open(t.Context(), v.id, item)
		catMust(t, e)
		if fails {
			unreadable(t, f.file)
		}
		w := &copyWork{file: f, target: protectedPromotion{episode: item.id, podcast: v.id, folder: item.folder, name: item.name, format: "mp3", hash: item.hash, size: item.size}}
		made, e := prepareDeliveryCopy(t.Context(), v.r, w)
		w.close()
		if errors.Is(e, errInspectionUncertain) != fails || !fails && (e != nil || made == nil) {
			t.Fatal(fails, made, e)
		}
	}
}

// A request of a chapter document gives up a refused picture for the feeds, too.
func TestChapterRequestRefusesPictureForFeedsNative(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"other bytes": func(path string) error {
			b, e := os.ReadFile(path)
			if e == nil {
				b[len(b)/2] ^= 1
				e = os.WriteFile(path, b, 0600)
			}
			return e
		},
		"missing": os.Remove,
		"unsafe":  func(path string) error { return os.Chmod(path, 0666) },
		"unread":  func(path string) error { return os.Chmod(path, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			v := newCheckedArchive(t)
			_ = v.list()
			d := v.g.delivery
			var picture, chapters string
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT a.asset_id,a.parent_id FROM companion_assets a JOIN delivery_checks c ON c.object_id=a.asset_id JOIN companion_assets p ON p.asset_id=a.parent_id WHERE a.kind=? AND a.storage_kind='file' AND p.mime!=? LIMIT 1`, chapterArtKind, simpleChaptersMIME).Scan(&picture, &chapters)
			}))
			before := v.use()
			old := before.stored[picture]
			if !before.uses(picture, old) {
				t.Fatal("result not used")
			}
			route := "/archive/" + v.id + "/asset/" + chapters
			if code, _, b := v.g.exchange(t, "GET", route, v.credential, nil, nil); code != http.StatusOK || !strings.Contains(string(b), picture) {
				t.Fatal("no picture", code, string(b))
			}
			catMust(t, damage(filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(picture))))
			code, _, b := v.g.exchange(t, "GET", route, v.credential, nil, nil)
			if code != http.StatusOK || strings.Contains(string(b), picture) {
				t.Fatal("the picture is still there", code, string(b))
			}
			look, _ := d.looks.get(picture)
			if name == "unread" {
				if look.rejected {
					t.Fatal("given up although nobody could look at it")
				}
			} else if !look.rejected || before.uses(picture, old) {
				t.Fatal("an earlier feed still uses it")
			}
		})
	}
}

// What a verification could not read is looked at again soon, not only in the
// next round.
func TestUnreadFileIsVerifiedAgainSoonNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id := v.episode()
	var extra string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT asset_id FROM companion_files LIMIT 1`).Scan(&extra)
	}))
	state := func(when time.Time, status string) {
		t.Helper()
		v.write(`UPDATE episodes SET verification_status=?,checked_at=? WHERE episode_id=?`, status, when.UnixMilli(), id)
		v.write(`INSERT INTO companion_file_observations(asset_id,status,checked_at) VALUES(?1,?2,?3) ON CONFLICT(asset_id) DO UPDATE SET status=?2,observed_sha256=NULL,checked_at=?3`, extra, status, when.UnixMilli())
	}
	pass := func() (audio, companion string) {
		t.Helper()
		at := catchUpCursor{}
		for range 1000 {
			var e error
			if at, e = verifyCatchUp(t.Context(), v.r, at); e != nil {
				t.Fatal(e)
			}
			if at.done {
				catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
					return q.QueryRowContext(t.Context(), `SELECT (SELECT verification_status FROM episodes WHERE episode_id=?),(SELECT status FROM companion_file_observations WHERE asset_id=?)`, id, extra).Scan(&audio, &companion)
				}))
				return audio, companion
			}
		}
		t.Fatal("no end")
		return "", ""
	}
	_, _ = pass()
	for _, c := range []struct {
		when         time.Duration
		status, want string
	}{
		{-time.Minute, "unreadable", "unreadable"},
		{-2 * unreadRecheck, "unreadable", "verified"},
		{time.Hour, "unreadable", "verified"}, // the clock was wrong
		{-2 * unreadRecheck, "missing", "missing"},
	} {
		state(time.Now().Add(c.when), c.status)
		if audio, companion := pass(); audio != c.want || companion != c.want {
			t.Fatal(c, audio, companion)
		}
	}
}

// Every check of a file reads through watchedReads, so that none takes a failed
// read for a result.
func TestChecksReadWatchedNative(t *testing.T) {
	files, e := filepath.Glob("*.go")
	catMust(t, e)
	direct := regexp.MustCompile(`\.file\.(ReadAt|Read)\(|\b(NewSectionReader|inspectCatalogueMedia|wavPackEnvelope|repairMedia|readBounded|ReadAll)\([^\n]*\.file[,)]`)
	other := map[string]bool{ // no files of the archive
		"catalogue_upgrade.go": true, // the database
		"rss_spool.go":         true, // what is about to be sent
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || other[name] {
			continue
		}
		b, e := os.ReadFile(name)
		catMust(t, e)
		for i, line := range strings.Split(string(b), "\n") {
			if direct.MatchString(line) {
				t.Error(fmt.Sprintf("%s:%d", name, i+1), strings.TrimSpace(line))
			}
		}
	}
}

// What becomes of a file, for each place that uses its result and each way in
// which a check can end. A row of a place is: is it in the feed, what does a
// request get, and does its result end for all feeds.
func TestEveryPlaceTellsResultsApartNative(t *testing.T) {
	type want struct {
		listed bool
		later  bool // the whole feed waits
		code   int
		ended  bool
	}
	gone := want{code: http.StatusNotFound, ended: true}
	otherBytes := func(path string) error {
		b, e := os.ReadFile(path)
		if e == nil {
			b[len(b)/2] ^= 1
			e = os.WriteFile(path, b, 0600)
		}
		return e
	}
	ends := []struct {
		name             string
		do               func(path string) error
		recording, extra want
	}{
		{"good", func(string) error { return nil }, want{listed: true, code: http.StatusOK}, want{listed: true, code: http.StatusOK}},
		{"other bytes", otherBytes, gone, gone},
		{"missing", os.Remove, gone, gone},
		{"shorter", func(path string) error { return os.Truncate(path, 1) }, gone, gone},
		{"unsafe", func(path string) error { return os.Chmod(path, 0666) }, gone, gone},
		{"unread", func(path string) error { return os.Chmod(path, 0) }, want{later: true, code: http.StatusServiceUnavailable}, want{code: http.StatusServiceUnavailable}},
		{"fault", nil, want{code: http.StatusServiceUnavailable}, want{code: http.StatusServiceUnavailable}},
	}
	for _, kind := range []string{"recording", transcriptKind, chaptersKind} {
		for _, end := range ends {
			for _, first := range []string{"feed", "request"} {
				t.Run(kind+"/"+end.name+"/"+first, func(t *testing.T) {
					v := newCheckedArchive(t)
					whole := v.list()
					var id, path string
					route, fault, expected := "asset", "extra", end.extra
					if kind == "recording" {
						id = v.episode()
						item, e := v.g.delivery.episode(t.Context(), v.id, id)
						catMust(t, e)
						path = filepath.Join(v.media, item.folder, item.name)
						route, fault, expected = "media", "recording", end.recording
					} else {
						catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
							return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN companion_assets ON asset_id=object_id WHERE kind=? AND storage_kind='file' LIMIT 1`, kind).Scan(&id)
						}))
						path = filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
					}
					address := "/" + route + "/" + id
					if !strings.Contains(whole, address) {
						t.Fatal("not in the feed at first")
					}
					if end.do == nil {
						v.write(`DELETE FROM delivery_checks`)
					}
					v.restart(time.Hour)
					before := v.use()
					old, stored := before.stored[id]
					if end.do == nil {
						_ = forceFault(t, fault)
					} else {
						catMust(t, end.do(path))
					}
					feed := func() {
						list := v.list()
						if (list == "later") != expected.later || strings.Contains(list, address) != expected.listed {
							t.Fatal("feed", list == "later", strings.Contains(list, address))
						}
					}
					request := func() {
						if code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+address, v.credential, nil, nil); code != expected.code {
							t.Fatal("request", code)
						}
					}
					ended := func(after string) {
						look, _ := v.g.delivery.looks.get(id)
						if look.rejected != expected.ended || stored && expected.ended && before.uses(id, old) {
							t.Fatal("result after", after, look.rejected)
						}
					}
					steps := []func(){feed, request}
					if first == "request" {
						steps[0], steps[1] = request, feed
					}
					steps[0]()
					ended("the first")
					steps[1]()
					ended("both")
					if end.do == nil {
						// It was no result, so the next feed has the file again.
						faultProbe.Store(nil)
						if v.list() != whole {
							t.Fatal("the fault was remembered")
						}
					}
				})
			}
		}
	}
}

// The picture of a chapter that another request is just reading is read for a
// request of the chapters all the same. One that becomes unfit at the last
// moment is given up.
func TestChapterPictureAtAnyMomentNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	var picture, chapters string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT a.asset_id,a.parent_id FROM companion_assets a JOIN delivery_checks c ON c.object_id=a.asset_id JOIN companion_assets p ON p.asset_id=a.parent_id WHERE a.kind=? AND a.storage_kind='file' AND p.mime!=? LIMIT 1`, chapterArtKind, simpleChaptersMIME).Scan(&picture, &chapters)
	}))
	claim, e := companionClaim(t.Context(), v.r.catalogue, v.id, picture)
	catMust(t, e)
	open := func() *intentFile {
		dir, e := d.extraFolder(t.Context(), v.id, picture)
		catMust(t, e)
		defer dir.Close()
		f, e := d.openExtra(t.Context(), dir, v.id, picture, claim.hash, claim.size)
		catMust(t, e)
		t.Cleanup(func() { f.close() })
		return f
	}
	request := func() bool {
		start := time.Now()
		code, _, b := v.g.exchange(t, "GET", "/archive/"+v.id+"/asset/"+chapters, v.credential, nil, nil)
		if code != http.StatusOK || time.Since(start) > 5*time.Second {
			t.Fatal(code, time.Since(start))
		}
		return strings.Contains(string(b), picture)
	}
	f := open()
	key := rssDigestKey{f.id, claim.hash}
	d.mu.Lock()
	d.verified.remove(key)
	d.partial[key] = &rssDigestProgress{busy: true}
	d.mu.Unlock()
	if !request() {
		t.Fatal("no picture while it is read elsewhere")
	}
	d.mu.Lock()
	delete(d.partial, key)
	d.mu.Unlock()

	path := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(picture))
	before := v.use()
	old := before.stored[picture]
	if !before.uses(picture, old) {
		t.Fatal("result not used")
	}
	// As between the check of the content and the last look at the file.
	catMust(t, os.Chmod(path, 0666))
	if e := d.keepExactPicture(t.Context(), nil, v.id, claim, f); !errors.Is(e, errFileChanged) {
		t.Fatal(e)
	}
	if look, _ := d.looks.get(picture); !look.rejected || before.uses(picture, old) {
		t.Fatal("an earlier feed still uses it")
	}
	catMust(t, os.Chmod(path, 0600))

	// As while it is decoded.
	v.write(`DELETE FROM picture_checks`)
	v.restart(time.Hour)
	d = v.g.delivery
	before = v.use()
	probe := func(what string) {
		if what == "picture file" {
			_ = os.Chmod(path, 0666)
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	if request() {
		t.Fatal("the picture is still there")
	}
	if look, _ := d.looks.get(picture); !look.rejected {
		t.Fatal("not given up")
	}
}

// A request only says that something is gone if that is known.
func TestAnswerForExtraNative(t *testing.T) {
	late, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		e    error
		code int
	}{
		{errMediaHeld, 404}, {errCover, 404}, {errAcquisitionHeld, 404}, {errRSSDigestMismatch, 404}, {sql.ErrNoRows, 404},
		{errInspectionUncertain, 503}, {errCatalogue, 503}, {errWriterBusy, 503}, {errRSSVerificationIncomplete, 503},
		{fmt.Errorf("%w: %w", errMediaHeld, errCheckFault), 503}, {errors.Join(errMediaHeld, context.DeadlineExceeded), 503},
		{orLate(late, errMediaHeld), 503},
	} {
		w := httptest.NewRecorder()
		if companionRefused(w, httptest.NewRequest("GET", "/", nil), c.e); w.Code != c.code {
			t.Error(c.e, w.Code)
		}
	}
	if orLate(late, nil) != nil {
		t.Error("a finished check counts as late")
	}
}

// Only a file that was read to its end shows that an address is nowhere.
func TestAddressSearchNeedsWholeFilesNative(t *testing.T) {
	v := newCheckedArchive(t)
	path := ""
	search := func() error {
		s := unusedLocators{seen: time.Now().Add(-10 * 365 * 24 * time.Hour), due: map[string]bool{"x": true}, owners: map[string][]string{"synthetic-nowhere": {"x"}}}
		return s.searchFiles(t.Context(), v.r, v.id, &secretMatcher{secrets: []string{"synthetic-nowhere"}}, time.Now())
	}
	catMust(t, search())
	var id string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT asset_id FROM companion_assets WHERE podcast_id=? AND storage_kind='file' AND kind=? LIMIT 1`, v.id, transcriptKind).Scan(&id)
	}))
	path = filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
	whole, e := os.ReadFile(path)
	catMust(t, e)
	for name, change := range map[string]func() error{
		"shorter":     func() error { return os.Truncate(path, 1) },
		"other bytes": func() error { return os.WriteFile(path, make([]byte, len(whole)), 0600) },
	} {
		probe := func(what string) {
			if what == "addresses in an extra" {
				_ = change()
			}
		}
		time.Sleep(20 * time.Millisecond) // file times are coarse
		faultProbe.Store(&probe)
		e := search()
		faultProbe.Store(nil)
		if !errors.Is(e, errInspectionUncertain) {
			t.Error(name, e)
		}
		catMust(t, os.WriteFile(path, whole, 0600))
	}
	catMust(t, search())
}

// A file that ends early was not read, whatever a check says.
func TestShortReadIsNoResultNative(t *testing.T) {
	for _, c := range []struct {
		size, at int64
		n        int
		failed   bool
	}{
		{10, 0, 10, false}, {10, 0, 20, false}, {10, 10, 1, false}, {10, 12, 1, false}, // the ordinary end
		{11, 0, 20, true}, {11, 10, 1, true}, {11, 0, 10, false},
	} {
		r := watchReads(strings.NewReader("0123456789"), c.size)
		_, _ = r.ReadAt(make([]byte, c.n), c.at)
		if errors.Is(r.verdict(nil), errInspectionUncertain) != c.failed {
			t.Error(c)
		}
	}
	path := filepath.Join(t.TempDir(), "synthetic")
	catMust(t, os.WriteFile(path, []byte("0123456789"), 0600))
	file, e := os.Open(path)
	catMust(t, e)
	f := &intentFile{file: file}
	var before unix.Stat_t
	catMust(t, unix.Fstat(int(file.Fd()), &before))
	if e := f.endedEarly(before); !unseen(e) {
		t.Error("the same file is refused", e)
	}
	catMust(t, os.Truncate(path, 5))
	if e := f.endedEarly(before); !refused(e) {
		t.Error("a shorter file is not refused", e)
	}
	catMust(t, file.Close())
	if e := f.endedEarly(before); !unseen(e) {
		t.Error("a file that can't be looked at is refused", e)
	}
}

// A fault while a download, a private original or a copy for apps is examined
// is not recorded as something about the file.
func TestFaultIsNoRecordedResultNative(t *testing.T) {
	fault := fmt.Errorf("%w: %w", errMediaHeld, errCheckFault)
	ctx, scan := withAudioScan(t.Context(), "")
	if noteAssessed(ctx, fault); !scan.undecided {
		t.Error("counts as examined")
	}
	if companionAudioRetryDelay(fault) != companionAudioRetry || companionAudioRetryDelay(errMediaHeld) != companionAudioRejectedRetry {
		t.Error("tried again as late as after a refusal")
	}
	v := newCheckedArchive(t)
	_ = v.list()
	item, e := v.g.delivery.episode(t.Context(), v.id, v.episode())
	catMust(t, e)
	open := func() (*intentFile, protectedPromotion) {
		f, e := v.g.delivery.open(t.Context(), v.id, item)
		catMust(t, e)
		return f, protectedPromotion{episode: item.id, podcast: v.id, folder: item.folder, name: item.name, format: "mp3", hash: item.hash, size: item.size}
	}
	for _, name := range []string{"audio", "recording"} {
		forceFault(t, name)
		f, target := open()
		w := &copyWork{file: f, target: target, framed: true}
		if made, e := prepareDeliveryCopy(t.Context(), v.r, w); name == "recording" && made != nil && made.outcome != copyReady && e == nil {
			t.Error(name, "stored as", made.outcome)
		}
		w.close()
	}
}

// A private original whose examination has a fault is examined again, too.
func TestFaultIsNoResultOfPrivateOriginal(t *testing.T) {
	r, _, episode, _, _, _ := protectionRecoveryFixture(t, false)
	job, e := nextCatalogueJob(t.Context(), r.catalogue, testPodcastID)
	catMust(t, e)
	unlock := lockPodcast(testPodcastID)
	defer unlock()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	forceFault(t, "audio")
	catMust(t, ingestCatalogueEpisode(t.Context(), r, nativeFixtureClient(raw), job))
	w, e := beginProtectedPromotion(t.Context(), r, testPodcastID, episode, nil)
	catMust(t, e)
	if w != nil {
		w.close()
		t.Error("counts as damaged")
	}
	var recorded int
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM delivery_copies WHERE episode_id=?1)+(SELECT count(*) FROM media_assessments WHERE episode_id=?1) FROM protected_originals WHERE episode_id=?1`, episode).Scan(&recorded)
	}))
	if recorded != 0 {
		t.Error("the fault was recorded as a result")
	}
}

// The same places when the file changes while it is checked. Extras end within
// the same feed, which does not begin again because of them.
func TestChangeDuringCheckNative(t *testing.T) {
	other := func(path string) error {
		b, e := os.ReadFile(path)
		if e == nil {
			b[len(b)/2] ^= 1
			e = os.WriteFile(path, b, 0600)
		}
		return e
	}
	changes := map[string]func(path string) error{
		"other bytes": other,
		"replaced": func(path string) error {
			b, e := os.ReadFile(path)
			if e == nil {
				b[len(b)/2] ^= 1
				e = errors.Join(os.WriteFile(path+"-new", b, 0600), os.Rename(path+"-new", path))
			}
			return e
		},
		"missing": os.Remove,
		"unsafe":  func(path string) error { return os.Chmod(path, 0666) },
		"shorter": func(path string) error { return os.Truncate(path, 1) },
		"same bytes": func(path string) error {
			b, e := os.ReadFile(path)
			if e == nil {
				e = os.WriteFile(path, b, 0600)
			}
			return e
		},
	}
	for _, kind := range []string{"recording", transcriptKind, chaptersKind, chapterArtKind} {
		for name, change := range changes {
			for _, first := range []string{"feed", "request"} {
				if kind == chapterArtKind && first == "feed" {
					continue // only the chapters link to it
				}
				t.Run(kind+"/"+name+"/"+first, func(t *testing.T) {
					v := newCheckedArchive(t)
					whole := v.list()
					d := v.g.delivery
					var id, parent, path string
					probed := "extra"
					if kind == "recording" {
						id, probed = v.episode(), "recording"
						item, e := d.episode(t.Context(), v.id, id)
						catMust(t, e)
						path = filepath.Join(v.media, item.folder, item.name)
					} else {
						e := v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
							return q.QueryRowContext(t.Context(), `SELECT a.asset_id,coalesce(a.parent_id,'') FROM companion_assets a JOIN delivery_checks c ON c.object_id=a.asset_id LEFT JOIN companion_assets p ON p.asset_id=a.parent_id WHERE a.kind=? AND a.storage_kind='file' AND coalesce(p.mime,'')!=? LIMIT 1`, kind, simpleChaptersMIME).Scan(&id, &parent)
						})
						catMust(t, e)
						path = filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
						if kind == chapterArtKind {
							probed = "picture file"
						}
					}
					address := "/" + map[bool]string{true: "media", false: "asset"}[kind == "recording"] + "/" + id
					v.write(`DELETE FROM delivery_checks`)
					v.write(`DELETE FROM picture_checks`)
					v.restart(time.Hour)
					d = v.g.delivery
					if kind != "recording" {
						d.feedPatience = 0
						if name == "missing" || name == "replaced" {
							// Copies for apps are in the same folder. If its names
							// change, the feed begins once more.
							d.feedPatience = 300 * time.Millisecond
						}
					}
					// Which file is being checked can't be told, so the first check of
					// the kind after this one was opened changes it.
					var done atomic.Bool
					probe := func(what string) {
						if what != probed || done.Load() {
							return
						}
						d.mu.Lock()
						open := false
						for _, x := range d.changes.names.entries {
							open = open || x.Value.(rssEvidenceEntry[rssWatchedName, *rssChangeToken]).key.name == filepath.Base(path)
						}
						d.mu.Unlock()
						if open && !done.Swap(true) {
							catMust(t, change(path))
						}
					}
					faultProbe.Store(&probe)
					t.Cleanup(func() { faultProbe.Store(nil) })
					request := func() (int, bool) {
						if kind == chapterArtKind {
							code, _, b := v.g.exchange(t, "GET", "/archive/"+v.id+"/asset/"+parent, v.credential, nil, nil)
							return code, strings.Contains(string(b), id)
						}
						code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+address, v.credential, nil, nil)
						return code, code == http.StatusOK
					}
					start := time.Now()
					if first == "feed" {
						list := v.list()
						if list == "later" || name != "same bytes" && strings.Contains(list, address) {
							t.Fatal("feed", list == "later")
						}
					} else if code, sent := request(); sent != (name == "same bytes") || !sent && code == http.StatusOK != (kind == chapterArtKind) {
						t.Fatal("request", code, sent)
					}
					if time.Since(start) > 10*time.Second {
						t.Fatal("took", time.Since(start))
					}
					if !done.Load() {
						t.Fatal("not checked")
					}
					look, _ := d.looks.get(id)
					if name == "same bytes" {
						if v.list() != whole {
							t.Fatal("the same file counts as another one")
						}
						return
					}
					if !look.rejected {
						t.Fatal("not given up")
					}
				})
			}
		}
	}
}

// A request does not begin a background check again that ended without a result.
func TestBackgroundCheckRunsOncePerRequestNative(t *testing.T) {
	for _, fault := range []bool{true, false} {
		v := newCheckedArchive(t)
		_ = v.list()
		d := v.g.delivery
		item, e := d.episode(t.Context(), v.id, v.episode())
		catMust(t, e)
		path := filepath.Join(v.media, item.folder, item.name)
		raw := make([]byte, rssInlineProofBytes+1) // too large to be checked at once
		copy(raw, "ID3")
		catMust(t, os.WriteFile(path, raw, 0600))
		catMust(t, os.Chmod(path, os.FileMode(v.r.permissions.fileMode(false))))
		item.hash, item.size, item.scan = catalogueDigest(raw), int64(len(raw)), ""
		f, e := d.open(t.Context(), v.id, item)
		catMust(t, e)
		defer f.close()
		catMust(t, d.verify(t.Context(), f, item.hash))
		var calls atomic.Int32
		probe := func(what string) {
			if what == "recording" {
				if calls.Add(1); fault {
					panic(faultSecret)
				}
				lostFile(path)
			}
		}
		faultProbe.Store(&probe)
		t.Cleanup(func() { faultProbe.Store(nil) })
		ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), proofEndKey{}, new(proofEnd)), 5*time.Second)
		start := time.Now()
		e = d.awaitEvidence(ctx, f, func() error { _, e := d.archiveProof(ctx, f, item); return e })
		cancel()
		d.proofDone.Wait()
		faultProbe.Store(nil)
		if !unseen(e) || calls.Load() != 1 || time.Since(start) > 3*time.Second {
			t.Error(fault, e, calls.Load(), time.Since(start))
		}
	}
}

// What was open is no evidence for a file that has its name now.
func TestReplacedPictureIsNotVerifiedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	var id string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT asset_id FROM companion_assets JOIN delivery_checks ON object_id=asset_id WHERE kind=? AND storage_kind='file' LIMIT 1`, chapterArtKind).Scan(&id)
	}))
	c, e := companionClaim(t.Context(), v.r.catalogue, v.id, id)
	catMust(t, e)
	dir, e := d.extraFolder(t.Context(), v.id, id)
	catMust(t, e)
	defer dir.Close()
	f, e := d.openExtra(t.Context(), dir, v.id, id, c.hash, c.size)
	catMust(t, e)
	defer f.close()
	path := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
	raw, e := os.ReadFile(path)
	catMust(t, e)
	catMust(t, os.Rename(path, path+"-old"))
	catMust(t, os.WriteFile(path, raw, 0600))
	if e := d.verifyPicture(t.Context(), nil, v.id, f, c); !errors.Is(e, errFileChanged) {
		t.Fatal("the same picture under the name", e)
	}
	catMust(t, os.WriteFile(path, make([]byte, len(raw)), 0600))
	if e := d.verifyPicture(t.Context(), nil, v.id, f, c); !errors.Is(e, errFileChanged) {
		t.Fatal("another picture under the name", e)
	}
	if look, _ := d.looks.get(id); !look.rejected {
		t.Fatal("not given up")
	}
}

// Other audio of an episode that changes during its check is looked at once
// more in the same feed.
func TestOtherAudioChangedDuringCheckNative(t *testing.T) {
	for _, same := range []bool{true, false} {
		for _, always := range []bool{true, false} {
			v := newCheckedArchive(t)
			_ = v.list()
			d := v.g.delivery
			var id string // of an episode whose own file is sent
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN episodes ON episode_id=object_id WHERE final_size>0 AND episode_id NOT IN (SELECT episode_id FROM protected_originals) AND format='mp3' LIMIT 1`).Scan(&id)
			}))
			ctx, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			item, e := d.episode(ctx, v.id, id)
			catMust(t, e)
			raw, e := os.ReadFile(filepath.Join(v.media, item.folder, item.name))
			catMust(t, e)
			item.id, item.name, item.stamp, item.format = "synthetic-other-audio", "synthetic-other-audio", "", "mp3"
			path := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), item.name)
			catMust(t, os.WriteFile(path, raw, 0600))
			var calls int
			probe := func(what string) {
				if what != "recording" {
					return
				}
				if calls++; calls > 1 && !always {
					return
				}
				b := slices.Clone(raw)
				if !same {
					b[len(b)/2] ^= 1
				}
				catMust(t, os.WriteFile(path, b, 0600))
			}
			faultProbe.Store(&probe)
			t.Cleanup(func() { faultProbe.Store(nil) })
			allowed, e := d.otherRecordingAllowed(ctx, v.id, item)
			faultProbe.Store(nil)
			done()
			look, _ := d.looks.get(item.id)
			if e != nil || allowed != (same && !always) || !same && !look.rejected {
				t.Error(same, always, allowed, e, look.rejected)
			}
		}
	}
}

// moment is a context that changes something when a check asks it the n-th time
// whether it has ended. Every check does that between its steps. With late, its
// time is over from then on.
type moment struct {
	context.Context
	n    *atomic.Int32
	late bool
	then func()
}

func (m moment) Err() error {
	// The database asks in the background, also after the check.
	if !bytes.Contains(debug.Stack(), []byte("created by database/sql")) && m.n.Add(-1) == 0 {
		m.then()
	}
	if m.late && m.n.Load() <= 0 {
		return context.DeadlineExceeded
	}
	return m.Context.Err()
}

// A change between any two steps of a check ends every earlier result, also if
// the check then meets a program fault or runs out of time. What is there now is
// checked from the beginning, in the background if necessary, and nothing about
// the file before is remembered for it.
func TestChangeBetweenStepsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range []string{"recording", transcriptKind, chaptersKind, artworkKind, chapterArtKind, audioKind} {
		var id, hash string
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			if kind == audioKind || kind == "recording" {
				return q.QueryRowContext(t.Context(), `SELECT episode_id,final_sha256 FROM episodes WHERE phase='archived' AND format='mp3' AND episode_id NOT IN (SELECT episode_id FROM protected_originals) LIMIT 1`).Scan(&id, &hash)
			}
			return q.QueryRowContext(t.Context(), `SELECT a.asset_id,a.sha256 FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.kind=? AND a.state='retained' LIMIT 1`, kind).Scan(&id, &hash)
		}))
		folder := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id))
		path := filepath.Join(folder, companionFilename(id))
		source, object := path, id
		mode := os.FileMode(0600)
		if kind == "recording" {
			item, e := v.g.delivery.episode(t.Context(), v.id, id)
			catMust(t, e)
			folder = filepath.Join(v.media, item.folder)
			path = filepath.Join(folder, item.name)
			source, mode = path, os.FileMode(v.r.permissions.fileMode(false))
		} else if kind == audioKind { // no episode of this archive has other audio
			item, e := v.g.delivery.episode(t.Context(), v.id, id)
			catMust(t, e)
			source, path, object = filepath.Join(v.media, item.folder, item.name), filepath.Join(folder, "synthetic-other-audio"), "synthetic-other-audio"
		}
		raw, e := os.ReadFile(source)
		catMust(t, e)
		// Decoders and parsers refuse these bytes, texts already when opened.
		damaged := append([]byte{0xfe, 0xff}, bytes.Repeat([]byte{0xff}, len(raw)-2)...)
		inPlace := func(b []byte) {
			f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
			catMust(t, e)
			_, e = f.WriteAt(b, 0) // never shorter meanwhile
			catMust(t, errors.Join(e, f.Close()))
		}
		replaced := func(b []byte) {
			catMust(t, os.WriteFile(path+"-new", b, 0600))
			catMust(t, os.Chmod(path+"-new", mode))
			catMust(t, os.Rename(path+"-new", path))
		}
		// The file that was opened stays as it is, in a folder that was moved.
		moved := func(b []byte) {
			catMust(t, os.Rename(folder, folder+"-old"))
			catMust(t, os.CopyFS(folder, os.DirFS(folder+"-old")))
			catMust(t, os.Chmod(folder, 0700))
			files, e := os.ReadDir(folder)
			catMust(t, e)
			for _, f := range files {
				catMust(t, os.Chmod(filepath.Join(folder, f.Name()), 0600))
			}
			catMust(t, os.WriteFile(path, b, 0600))
			catMust(t, os.RemoveAll(folder+"-old"))
		}
		for _, c := range []struct {
			name          string
			before, after []byte
			change        func([]byte)
			end           string
		}{
			{"same", raw, raw, inPlace, ""}, {"same", raw, raw, inPlace, "fault"}, {"same", raw, raw, inPlace, "late"},
			{"damaged", raw, damaged, inPlace, ""}, {"damaged", raw, damaged, inPlace, "fault"}, {"damaged", raw, damaged, inPlace, "late"},
			{"damaged, replaced", raw, damaged, replaced, ""}, {"damaged, folder moved", raw, damaged, moved, ""}, {"damaged, folder moved", raw, damaged, moved, "fault"},
			{"repaired", damaged, raw, replaced, ""}, {"repaired", damaged, raw, replaced, "fault"}, {"repaired, folder moved", damaged, raw, moved, ""},
		} {
			if kind == "recording" && strings.HasSuffix(c.name, "moved") {
				continue // a feed holds the folder of the episodes open
			}
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil // the archive's own check would record the other bytes
			steps := 0
			for changed := true; changed; steps++ {
				inPlace(c.before) // no earlier result applies to a file written anew
				d.mu.Lock()
				d.looks.remove(object)
				d.mu.Unlock()
				work, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
				var meta PodcastMeta
				catMust(t, v.r.catalogue.read(work, func(q *sql.Conn) (e error) {
					if meta, e = catalogueMeta(work, q, v.id); e == nil {
						e = v.r.catalogue.classify(work, q, v.id, &meta)
					}
					return e
				}))
				check := func(ctx context.Context) (bool, error) {
					switch kind {
					case "recording":
						item, e := d.episode(work, v.id, id)
						catMust(t, e)
						dir, e := os.Open(folder)
						catMust(t, e)
						defer dir.Close()
						allowed, reason := d.episodeAllowed(ctx, v.id, dir, item, uint32(mode))
						if reason != "" {
							return false, errors.New(reason)
						}
						return allowed, nil
					case audioKind:
						item, e := d.episode(work, v.id, id)
						catMust(t, e)
						item.id, item.name, item.stamp, item.format = object, object, "", "mp3"
						return d.otherRecordingAllowed(ctx, v.id, item)
					case chapterArtKind:
						return startingAgain(func() (bool, error) {
							e := d.chapterPicture(ctx, nil, v.id, id, hash)
							if refused(e) || unseen(e) {
								return false, nil
							}
							return e == nil, e
						})
					}
					p, e := d.companionProof(ctx, v.id, d.origin+"/archive/"+v.id, companionRSSRef{id: id, kind: kind, hash: hash, file: true}, &meta, archiveProofContext(&meta), nil)
					return p.allowed, e
				}
				var n atomic.Int32
				var fault atomic.Bool
				var opened bool
				n.Store(int32(steps + 1))
				probe := func(string) {
					if fault.Swap(false) {
						panic(faultSecret)
					}
				}
				faultProbe.Store(&probe)
				allowed, e := check(moment{work, &n, c.end == "late", func() {
					if !d.mu.TryLock() {
						opened = true // the digest is being recorded
					} else {
						for _, x := range d.changes.names.entries {
							token := x.Value.(rssEvidenceEntry[rssWatchedName, *rssChangeToken])
							opened = opened || token.key.name == filepath.Base(path) && d.changes.valid(token.value)
						}
						d.mu.Unlock()
					}
					c.change(c.after)
					fault.Store(c.end == "fault")
				}})
				d.proofDone.Wait()
				faultProbe.Store(nil)
				changed = n.Load() <= 0
				look, _ := d.looks.get(object)
				if allowed && changed && bytes.Equal(c.after, damaged) {
					t.Error(kind, c.name, c.end, steps, "listed")
				}
				if e != nil && c.end != "late" {
					t.Error(kind, c.name, c.end, steps, e)
				}
				// If it changed before, nobody may have looked at it at all.
				if (opened || c.end == "" && changed) && bytes.Equal(c.after, damaged) && !look.rejected {
					t.Error(kind, c.name, c.end, steps, "an earlier result still counts")
				}
				if !changed && allowed != bytes.Equal(c.before, raw) {
					t.Error(kind, c.name, c.end, steps, "unchanged, but", allowed)
				}
				inPlace(raw)
				if allowed, e = check(work); !allowed || e != nil {
					t.Error(kind, c.name, c.end, steps, "not listed any more", e)
				}
				done()
			}
			if steps < 3 {
				t.Error(kind, "had only", steps, "steps")
			}
		}
	}
}

// A request that waits while its background check ends begins no other one.
func TestEndedCheckIsNotBegunAgainNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.restart(time.Hour)
	d := v.g.delivery
	item, e := d.episode(t.Context(), v.id, v.episode())
	catMust(t, e)
	f, e := d.open(t.Context(), v.id, item)
	catMust(t, e)
	defer f.close()
	catMust(t, d.verify(t.Context(), f, item.hash))
	var calls atomic.Int32
	probe := func(what string) {
		if what == "recording" {
			calls.Add(1)
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	end, result := new(proofEnd), make(chan error)
	d.mu.Lock()
	go func() {
		_, e := d.archiveProof(context.WithValue(t.Context(), proofEndKey{}, end), f, item)
		result <- e
	}()
	time.Sleep(50 * time.Millisecond)
	end.note(errInspectionUncertain)
	d.mu.Unlock()
	if e := <-result; !unseen(e) || calls.Load() != 0 {
		t.Fatal(e, calls.Load())
	}
}

// A transcript of which the beginning already shows that it can't be sent is
// only refused as it is if it is what was archived.
func TestDamagedBeginningEndsEarlierResultsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	var id string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN companion_assets ON asset_id=object_id WHERE kind='transcript' LIMIT 1`).Scan(&id)
	}))
	path := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
	raw, e := os.ReadFile(path)
	catMust(t, e)
	d := v.g.delivery
	d.hint = nil
	catMust(t, os.WriteFile(path, append([]byte{0xff, 0xfe}, raw[2:]...), 0600))
	evidence := companionFileEvidence{kind: transcriptKind, representation: "text/plain; charset=utf-8", hash: catalogueDigest(raw), size: int64(len(raw))}
	if _, e = d.openCompanionFileEvidence(t.Context(), v.r, v.id, id, PodcastMeta{}, evidence); !refused(e) {
		t.Fatal(e)
	}
	if look, _ := d.looks.get(id); !look.rejected {
		t.Fatal("an earlier result still counts")
	}
}

// A change is also noticed by a background check whose request is over.
func TestBackgroundCheckNoticesChangeNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	d.hint = nil
	item, e := d.episode(t.Context(), v.id, v.episode())
	catMust(t, e)
	path := filepath.Join(v.media, item.folder, item.name)
	raw := make([]byte, rssInlineProofBytes+1) // too large to be checked at once
	copy(raw, "ID3")
	catMust(t, os.WriteFile(path, raw, 0600))
	catMust(t, os.Chmod(path, os.FileMode(v.r.permissions.fileMode(false))))
	item.hash, item.size, item.scan = catalogueDigest(raw), int64(len(raw)), ""
	f, e := d.open(t.Context(), v.id, item)
	catMust(t, e)
	catMust(t, d.verify(t.Context(), f, item.hash))
	d.mu.Lock()
	d.looks.remove(item.id)
	d.mu.Unlock()
	probe := func(what string) {
		if what == "recording" {
			catMust(t, os.WriteFile(path, raw[1:], 0600))
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	if _, e = d.archiveProof(t.Context(), f, item); !errors.Is(e, errRSSProofIncomplete) {
		t.Fatal(e)
	}
	f.close()
	d.proofDone.Wait()
	if look, _ := d.looks.get(item.id); !look.rejected {
		t.Fatal("an earlier result still counts")
	}
}
