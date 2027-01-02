package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"runtime"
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
		f, e := d.openExtra(dir, v.id, picture, claim.hash, claim.size)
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
	n := int64(0)
	for name, change := range map[string]func() error{
		"shorter":     func() error { n++; return os.Truncate(path, n) }, // the same size again can be no change
		"other bytes": func() error { return os.WriteFile(path, make([]byte, len(whole)), 0600) },
	} {
		probe := func(what string) {
			if what == "addresses in an extra" {
				time.Sleep(20 * time.Millisecond) // file times are coarse
				_ = change()
			}
		}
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
	f, e := d.openExtra(dir, v.id, id, c.hash, c.size)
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

func (d *rssDelivery) otherRecordingAllowed(ctx context.Context, podcast string, item rssFile) (bool, error) {
	withheld, e := d.otherRecordingWithheld(ctx, podcast, item)
	return withheld == nil && e == nil, e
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

// kindFile is one file of a kind and the check of it for a feed.
type kindFile struct {
	v              *checkedArchive
	kind, id, hash string
	object         string // under which its results are known
	folder, path   string
	mode           os.FileMode
	raw            []byte
}

func newKindFile(v *checkedArchive, kind string) *kindFile {
	t := v.t
	t.Helper()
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
	return &kindFile{v, kind, id, hash, object, folder, path, mode, raw}
}

// checks prepares the checks of the file for a feed with this context.
func (f *kindFile) checks(work context.Context) func(context.Context) (bool, error) {
	v, t, d := f.v, f.v.t, f.v.g.delivery
	t.Helper()
	meta := v.meta(work)
	return func(ctx context.Context) (bool, error) {
		checks := feedChecksOf(ctx)
		switch f.kind {
		case "recording":
			item, e := d.episode(work, v.id, f.id)
			catMust(t, e)
			dir, e := os.Open(f.folder)
			catMust(t, e)
			defer dir.Close()
			allowed, reason := d.episodeAllowed(ctx, v.id, dir, item, uint32(f.mode))
			if reason != "" {
				return false, errors.New(reason)
			}
			return allowed, nil
		case audioKind:
			item, e := d.episode(work, v.id, f.id)
			catMust(t, e)
			item.id, item.name, item.stamp, item.format = f.object, f.object, "", "mp3"
			return d.otherRecordingAllowed(ctx, v.id, item)
		case chapterArtKind:
			return startingAgain(func() (bool, error) {
				e := d.chapterPicture(ctx, checks, v.id, f.id, f.hash)
				if refused(e) || unseen(e) {
					return false, nil
				}
				return e == nil, e
			})
		}
		p, e := d.companionProof(ctx, v.id, d.origin+"/archive/"+v.id, companionRSSRef{id: f.id, kind: f.kind, hash: f.hash, file: true}, &meta, archiveProofContext(&meta), nil)
		return p.allowed, e
	}
}

func (v *checkedArchive) meta(ctx context.Context) (meta PodcastMeta) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(ctx, func(q *sql.Conn) (e error) {
		if meta, e = catalogueMeta(ctx, q, v.id); e == nil {
			e = v.r.catalogue.classify(ctx, q, v.id, &meta)
		}
		return e
	}))
	return meta
}

var fileKinds = []string{"recording", transcriptKind, chaptersKind, artworkKind, chapterArtKind, audioKind}

// A change between any two steps of a check ends every earlier result, also if
// the check then meets a program fault or runs out of time. What is there now is
// checked from the beginning, in the background if necessary, and nothing about
// the file before is remembered for it.
func TestChangeBetweenStepsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range fileKinds {
		file := newKindFile(v, kind)
		folder, path, object, mode, raw := file.folder, file.path, file.object, file.mode, file.raw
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
				check := file.checks(work)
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

// A check that ends after a newer one accepted the file changes nothing about
// the newer result, whatever it found out about the file before.
func TestLateEndKeepsNewerResultNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range fileKinds {
		file := newKindFile(v, kind)
		for _, end := range []string{"changed", "folder moved", "other bytes", "missing", "refused", "newer one not watched", "watching begun again", "changed again", "moved again"} {
			moves := end == "folder moved" || end == "moved again"
			if kind == "recording" && moves {
				continue // the folder of the episodes has its own test
			}
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil
			catMust(t, os.WriteFile(file.path, file.raw, file.mode))
			catMust(t, os.Chmod(file.path, file.mode))
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			work := func() context.Context {
				ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				return ctx
			}
			check := func() {
				t.Helper()
				ctx := work()
				if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
					t.Fatal(kind, end, "not allowed", e)
				}
			}
			dir, e := os.Open(file.folder)
			catMust(t, e)
			change, e := d.watchName(dir, filepath.Base(file.path))
			dir.Close()
			catMust(t, e)
			old := &intentFile{change: change, podcast: v.id, object: file.object}
			move := func() {
				catMust(t, os.Rename(file.folder, file.folder+"-old"))
				catMust(t, os.Rename(file.folder+"-old", file.folder))
			}
			rewrite := func() {
				catMust(t, os.WriteFile(file.path, file.raw, 0600))
			}
			if moves {
				move()
			} else {
				rewrite()
			}
			finding := change.found()
			if end == "watching begun again" {
				d.mu.Lock()
				_ = d.changes.valid(change) // notices the change
				d.changes.reset()
				d.mu.Unlock()
			}
			check() // the newer one
			row := func() (n int) {
				if kind == audioKind {
					return 0 // unknown to the catalogue, so it is not stored
				}
				if !v.r.results.finish(t.Context()) {
					t.Fatal("not stored")
				}
				catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
					return q.QueryRowContext(t.Context(), `SELECT count(*) FROM delivery_checks WHERE object_id=?`, file.object).Scan(&n)
				}))
				return n
			}
			before, gone := row(), false
			switch end {
			case "other bytes":
				d.rejectUnverified(verificationClassAudio, v.id, file.object, file.hash, 1, finding, errRSSDigestMismatch)
			case "refused":
				d.rejectUnverified(verificationClassAudio, v.id, file.object, file.hash, 1, finding, errAcquisitionHeld)
			case "missing":
				d.rejectFile(verificationClassAudio, v.id, file.object, file.hash, 1, finding, 1)
			case "newer one not watched":
				d.mu.Lock()
				d.changes.reset()
				d.mu.Unlock()
			case "changed again":
				rewrite()
				gone = true
			case "moved again":
				move()
				gone = true
			}
			if e := d.settled(old, nil); !errors.Is(e, errFileChanged) {
				t.Error(kind, end, e)
			}
			d.mu.Lock()
			look, _ := d.looks.get(file.object)
			d.mu.Unlock()
			if look.rejected != gone || !gone && row() != before || gone && row() != 0 || kind != audioKind && before != 1 {
				t.Error(kind, end, "given up:", look.rejected, "rows:", before, row())
			}
			check()
			done()
		}
	}
}

// A result is not used without opening its file if the file or its folder is
// known to have changed or moved, also after a look had to make room. If only
// nobody watched any more, it is.
func TestKnownChangeEndsUnopenedUseNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range []string{"recording", transcriptKind, chaptersKind, artworkKind, chapterArtKind} {
		file := newKindFile(v, kind)
		for _, change := range []string{"none", "not watched", "file written", "folder moved", "folder moved, look forgotten"} {
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
			if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
				t.Fatal(kind, change, allowed, e)
			}
			if !v.r.results.finish(t.Context()) {
				t.Fatal("not stored")
			}
			ctx, _ = d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), 0) // no time to open anything
			checks := feedChecksOf(ctx)
			unopened := func() bool {
				if kind == "recording" {
					item, e := d.episode(ctx, v.id, file.id)
					catMust(t, e)
					item.proofContext = checks.context
					return checks.unopened(item)
				}
				facts := pictureFacts
				if !pictureKind(kind) {
					var evidence companionFileEvidence
					catMust(t, v.r.catalogue.read(ctx, func(q *sql.Conn) error {
						return q.QueryRowContext(ctx, `SELECT mime FROM companion_assets WHERE asset_id=?`, file.id).Scan(&evidence.representation)
					}))
					facts = checks.textFacts(companionRSSRef{kind: kind}, evidence.representation, int64(len(file.raw)))
				}
				return checks.unopenedExtra(ctx, file.id, file.hash, facts)
			}
			if !unopened() {
				t.Fatal(kind, change, "has no result")
			}
			switch change {
			case "not watched":
				d.mu.Lock()
				d.changes.reset()
				d.mu.Unlock()
			case "file written":
				catMust(t, os.WriteFile(file.path, file.raw, 0600))
			case "folder moved", "folder moved, look forgotten":
				catMust(t, os.Rename(file.folder, file.folder+"-old"))
				if change != "folder moved" {
					d.mu.Lock()
					for d.looks.entries[file.object] != nil {
						d.forgetOldestLook()
					}
					d.mu.Unlock()
				}
			}
			if used := unopened(); used != (change == "none" || change == "not watched") {
				t.Error(kind, change, "used:", used)
			}
			if strings.HasPrefix(change, "folder moved") {
				catMust(t, os.Rename(file.folder+"-old", file.folder))
			}
			ctx, _ = d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
			if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
				t.Error(kind, change, "not listed any more", allowed, e)
			}
			done()
		}
	}
}

// A check that trusts an earlier result notices a change between any two of its
// steps, too, and then doesn't list what is no longer there.
func TestChangeDuringTrustedCheckNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range []string{transcriptKind, chaptersKind, artworkKind, chapterArtKind} {
		file := newKindFile(v, kind)
		for _, end := range []string{"changed", "changed, not watched", "late"} {
			steps, trusted := 0, false
			for changed := true; changed; steps++ {
				v.restart(time.Hour)
				d := v.g.delivery
				d.hint = nil
				base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
				meta := v.meta(base)
				ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
					t.Fatal(kind, end, allowed, e)
				}
				ctx, _ = d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				d.mu.Lock()
				d.looks.remove(file.object)
				d.mu.Unlock()
				var n atomic.Int32
				n.Store(int32(steps + 1))
				allowed, e := file.checks(ctx)(moment{ctx, &n, end == "late", func() {
					catMust(t, os.WriteFile(file.path, make([]byte, len(file.raw)), 0600))
					if d.mu.TryLock() {
						look, _ := d.looks.get(file.object)
						trusted = trusted || look.change != nil
						if end == "changed, not watched" {
							d.changes.reset()
						}
						d.mu.Unlock()
					}
				}})
				d.proofDone.Wait()
				if changed = n.Load() <= 0; allowed == changed || e != nil && end != "late" {
					t.Error(kind, end, steps, "allowed:", allowed, e)
				}
				catMust(t, os.WriteFile(file.path, file.raw, 0600))
				ctx, _ = d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
					t.Error(kind, end, steps, "not listed any more", allowed, e)
				}
				done()
			}
			if !trusted {
				t.Error(kind, end, "never changed after its result was trusted")
			}
		}
	}
}

// An episode whose file was missing when the feed read the folder, and that was
// put back and checked by a download before the feed came to it, keeps that
// result.
func TestRestoredBehindFeedKeepsResultNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.restart(time.Hour)
	d := v.g.delivery
	var ids []string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT episode_id FROM episodes WHERE phase='archived' AND episode_id NOT IN (SELECT episode_id FROM protected_originals) ORDER BY ordinal`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}))
	first, last := ids[0], ids[len(ids)-1]
	base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
	defer done()
	item, e := d.episode(base, v.id, last)
	catMust(t, e)
	path := filepath.Join(v.media, item.folder, item.name)
	away := v.media + "-away" // the feed would find another name with the same beginning
	catMust(t, os.Rename(path, away))
	v.write(`DELETE FROM delivery_checks WHERE object_id=?`, first)
	var once, missed, rejected atomic.Bool
	d.hint = func(_ context.Context, h verificationHint) {
		if h.key.object == last && once.Load() {
			d.mu.Lock()
			look, _ := d.looks.get(last)
			d.mu.Unlock()
			missed.Store(true)
			rejected.Store(look.rejected)
		}
	}
	probe := func(what string) {
		if what != "recording" || once.Swap(true) {
			return
		}
		catMust(t, os.Rename(away, path))
		meta := v.meta(base)
		ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
		dir, e := os.Open(filepath.Dir(path))
		catMust(t, e)
		defer dir.Close()
		if allowed, reason := d.episodeAllowed(ctx, v.id, dir, item, d.roots.permissions.fileMode(false)); !allowed {
			t.Error("not allowed", reason)
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	_ = v.list()
	if !missed.Load() || rejected.Load() {
		t.Fatal("checked:", once.Load(), "missed by the feed:", missed.Load(), "given up:", rejected.Load())
	}
}

// A feed that still has the result of an earlier state of an extra doesn't end
// the newer one that another feed has saved, also if nobody watches any more.
// If there is no newer one, the result ends for every feed.
func TestOwnOldResultKeepsNewerOneNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range []string{transcriptKind, chaptersKind, artworkKind, chapterArtKind} {
		file := newKindFile(v, kind)
		for _, c := range []struct {
			name             string
			again, unwatched bool
			trusted          bool // the newer feed relies on what an earlier one saved
		}{{name: "newer"}, {name: "newer, trusted", trusted: true}, {name: "newer, not watched", unwatched: true}, {name: "none", again: true, unwatched: true}} {
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			feed := func() context.Context {
				t.Helper()
				ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
					t.Fatal(kind, c.name, allowed, e)
				}
				v.stored()
				return ctx
			}
			earlier := feed()
			catMust(t, os.WriteFile(file.path, file.raw, 0600))
			_ = feed()
			if c.trusted {
				d.mu.Lock()
				d.looks.remove(file.id)
				d.mu.Unlock()
				_ = feed()
			}
			if c.unwatched {
				d.mu.Lock()
				d.changes.reset()
				d.mu.Unlock()
			}
			if c.again {
				catMust(t, os.WriteFile(file.path, file.raw, 0600))
			}
			dir, e := d.extraFolder(base, v.id, file.id)
			catMust(t, e)
			f, e := d.openExtra(dir, v.id, file.id, file.hash, int64(len(file.raw)))
			dir.Close()
			catMust(t, e)
			_, now, e := d.trustState(f, file.hash, "")
			catMust(t, e)
			feedChecksOf(earlier).rejectStamp(file.id, now, f)
			f.close()
			v.stored()
			var rows int
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT count(*) FROM delivery_checks WHERE object_id=?`, file.id).Scan(&rows)
			}))
			if look, _ := d.looks.get(file.id); look.rejected != c.again || (rows == 0) != c.again {
				t.Error(kind, c.name, "given up:", look.rejected, "rows:", rows)
			}
			done()
		}
	}
}

// An unsafe extra or recording ends the results up to when it was opened, and
// not one that was accepted after its repair.
func TestUnsafeOpenKeepsNewerResultNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range fileKinds {
		file := newKindFile(v, kind)
		for _, repaired := range []bool{false, true} {
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil
			catMust(t, os.WriteFile(file.path, file.raw, file.mode))
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			check := func() {
				t.Helper()
				ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
					t.Fatal(kind, repaired, allowed, e)
				}
			}
			check()
			catMust(t, os.Chmod(file.path, 0666))
			dir, e := os.Open(file.folder)
			catMust(t, e)
			before := d.fromNow()
			item := rssFile{id: file.object, name: filepath.Base(file.path), size: int64(len(file.raw))}
			_, e = d.openRSSFileAt(v.id, dir, item, uint32(file.mode))
			dir.Close()
			var why unopenedError
			if !errors.As(e, &why) || !why.at.watched || why.at.last <= before.last {
				t.Fatal(kind, "doesn't say when", e)
			}
			catMust(t, os.Chmod(file.path, file.mode))
			if repaired {
				check()
				d.mu.Lock()
				d.changes.reset()
				d.mu.Unlock()
			}
			d.rejectUnopened(verificationClassAudio, v.id, item, before, e)
			if look, _ := d.looks.get(file.object); look.rejected == repaired {
				t.Error(kind, "repaired:", repaired, "given up:", look.rejected)
			}
			check()
			done()
		}
	}
}

// A finding without a token leaves a newer result only while the file is watched.
func TestFindingWithoutTokenNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	d.hint = nil
	file := newKindFile(v, transcriptKind)
	for _, c := range []struct {
		name          string
		newer, watch  bool
		watched, gone bool
	}{{"older", false, true, false, true}, {"newer", true, true, false, false}, {"newer, not watched", true, false, false, true}, {"newer, not watched, with token", true, false, true, false}} {
		base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
		meta := v.meta(base)
		check := func() {
			ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
			if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
				t.Fatal(c.name, allowed, e)
			}
		}
		check()
		at := d.fromNow()
		at.watched = c.watched
		if c.newer {
			catMust(t, os.WriteFile(file.path, file.raw, 0600))
			check()
		}
		d.mu.Lock()
		if !c.watch {
			d.changes.reset()
		}
		d.rejectLooks(v.id, file.id, at)
		look, _ := d.looks.get(file.id)
		d.mu.Unlock()
		if look.rejected != c.gone {
			t.Error(c.name, "given up:", look.rejected)
		}
		done()
	}
}

// A file that is put back right after a feed has read its folder has a higher
// number than what the feed then says about it.
func TestListedFolderIsOlderThanItsNamesNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	folder := t.TempDir()
	dir, e := os.Open(folder)
	catMust(t, e)
	defer dir.Close()
	type list struct {
		names *directoryIndex
		at    foundAt
		e     error
	}
	result := make(chan list)
	d.mu.Lock()
	go func() {
		names, at, e := d.listFolder(t.Context(), dir)
		result <- list{names, at, e}
	}()
	time.Sleep(200 * time.Millisecond) // it waits for its number, before it reads
	catMust(t, os.WriteFile(filepath.Join(folder, "synthetic"), nil, 0600))
	change, e := d.changes.observe(dir, "synthetic")
	d.mu.Unlock()
	r := <-result
	catMust(t, errors.Join(e, r.e))
	defer r.names.close()
	if n, e := r.names.stemCount(t.Context(), "synthetic"); e != nil || n == 0 && change.order <= r.at.last {
		t.Fatal("an older list ends a newer result", n, e)
	}
}

// Something wrong with a file ends its results once. If the file is put back and
// accepted right after that, no later step of the check that found it ends the
// newer result, also if nobody watches the file any more.
func TestFindingEndsResultsOnceNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range fileKinds {
		file := newKindFile(v, kind)
		for _, wrong := range []string{"missing", "shorter", "other bytes", "other beginning", "folder missing"} {
			if wrong == "folder missing" && kind != audioKind {
				continue // nobody is told about it for the others
			}
			v.restart(time.Hour)
			d := v.g.delivery
			d.hint = nil
			put := func(b []byte) {
				t.Helper()
				catMust(t, os.WriteFile(file.path, b, file.mode))
				catMust(t, os.Chmod(file.path, file.mode))
			}
			put(file.raw)
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			check := func() (bool, error) {
				ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
				return file.checks(ctx)(ctx)
			}
			must := func() {
				t.Helper()
				if allowed, e := check(); !allowed || e != nil {
					t.Fatal(kind, wrong, allowed, e)
				}
			}
			must()
			other := bytes.Clone(file.raw)
			switch wrong {
			case "missing":
				catMust(t, os.Remove(file.path))
			case "shorter":
				put(file.raw[1:])
			case "other bytes":
				other[len(other)-1] ^= 1
				put(other)
			case "other beginning":
				copy(other, []byte{0xfe, 0xff})
				put(other)
			case "folder missing":
				catMust(t, os.Rename(file.folder, file.folder+"-old"))
			}
			var found int
			d.hint = func(_ context.Context, h verificationHint) {
				if h.key.object != file.object {
					return
				}
				if found++; found > 1 {
					return
				}
				d.mu.Lock()
				look, _ := d.looks.get(file.object)
				d.mu.Unlock()
				if !look.rejected {
					t.Error(kind, wrong, "not given up")
				}
				if wrong == "folder missing" {
					catMust(t, os.Rename(file.folder+"-old", file.folder))
				} else {
					put(file.raw)
				}
				must()
				d.mu.Lock()
				d.changes.reset()
				d.mu.Unlock()
			}
			if _, e := check(); e != nil { // it may have begun again and found the good file
				t.Error(kind, wrong, e)
			}
			d.proofDone.Wait()
			if look, _ := d.looks.get(file.object); found != 1 || look.rejected {
				t.Error(kind, wrong, "found:", found, "newer result given up:", look.rejected)
			}
			done()
		}
	}
}

// If the state of an open extra can't be read, that is not another state, and
// every result stays.
func TestUnreadStateKeepsResultsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.restart(time.Hour)
	d := v.g.delivery
	d.hint = nil
	file := newKindFile(v, chapterArtKind)
	base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
	defer done()
	meta := v.meta(base)
	feed := func() context.Context {
		ctx, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
		if allowed, e := file.checks(ctx)(ctx); !allowed || e != nil {
			t.Fatal(allowed, e)
		}
		return ctx
	}
	earlier := feed()
	catMust(t, os.WriteFile(file.path, file.raw, 0600))
	_ = feed()
	claim, e := companionClaim(base, v.r.catalogue, v.id, file.id)
	catMust(t, e)
	dir, e := d.extraFolder(base, v.id, file.id)
	catMust(t, e)
	defer dir.Close()
	f, e := d.openExtra(dir, v.id, file.id, claim.hash, claim.size)
	catMust(t, e)
	f.close()
	if e = d.exactPicture(earlier, feedChecksOf(earlier), v.id, f, claim, time.Now()); !unseen(e) {
		t.Fatal(e)
	}
	if look, _ := d.looks.get(file.id); look.rejected || look.stamp == "" {
		t.Fatal("given up")
	}
}

// endsIn has ended when this step of a check itself asks, which is after the
// folder was opened or the file was read.
type endsIn struct {
	context.Context
	step string
}

func (c endsIn) Err() error {
	pc := make([]uintptr, 1)
	runtime.Callers(2, pc)
	if f, _ := runtime.CallersFrames(pc).Next(); strings.HasSuffix(f.Function, ")."+c.step) {
		return context.Canceled
	}
	return c.Context.Err()
}

// What is known to be wrong with a file ends its results also if the time of the
// request is up. That the time is up says nothing about the file.
func TestFindingCountsAfterRequestEndedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	file := newKindFile(v, audioKind)
	for _, c := range []struct {
		name         string
		wrong, right func() error
		gone, hinted bool
	}{
		{"good", func() error { return nil }, func() error { return nil }, false, false},
		{"missing", func() error { return os.Remove(file.path) }, func() error { return nil }, true, true},
		{"shorter", func() error { return os.WriteFile(file.path, file.raw[1:], file.mode) }, func() error { return nil }, true, true},
		{"unsafe", func() error { return os.Chmod(file.path, 0666) }, func() error { return os.Chmod(file.path, file.mode) }, true, false},
		{"folder missing", func() error { return os.Rename(file.folder, file.folder+"-old") }, func() error { return os.Rename(file.folder+"-old", file.folder) }, true, true},
		{"folder unsafe", func() error { return os.Chmod(file.folder, 0777) }, func() error { return os.Chmod(file.folder, 0700) }, true, false},
	} {
		for _, newer := range []bool{false, true} {
			v.restart(time.Hour)
			d := v.g.delivery
			catMust(t, os.WriteFile(file.path, file.raw, file.mode))
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			meta := v.meta(base)
			feed, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
			check := file.checks(feed)
			accept := func() {
				t.Helper()
				if allowed, e := check(feed); !allowed || e != nil {
					t.Fatal(c.name, allowed, e)
				}
			}
			accept()
			catMust(t, c.wrong())
			d.mu.Lock()
			d.changes.reset() // nobody watched the file meanwhile
			d.mu.Unlock()
			hints, put := 0, false
			d.hint = func(ctx context.Context, h verificationHint) {
				if h.key.object != file.object {
					return
				}
				hints++
				if ctx.Err() != nil {
					t.Error(c.name, "nobody can note it any more")
				}
				if newer && hints == 1 {
					catMust(t, c.right())
					catMust(t, os.WriteFile(file.path, file.raw, file.mode))
					accept()
					d.mu.Lock()
					d.changes.reset()
					d.mu.Unlock()
					put = true
				}
			}
			if allowed, e := check(endsIn{feed, "lookAtRecording"}); allowed || !errors.Is(e, context.Canceled) {
				t.Error(c.name, allowed, e)
			}
			d.mu.Lock()
			look, _ := d.looks.get(file.object)
			d.mu.Unlock()
			if look.rejected != (c.gone && !put) || (hints > 0) != c.hinted || hints > 1 {
				t.Error(c.name, "newer:", newer, "given up:", look.rejected, "noted:", hints)
			}
			if !put {
				catMust(t, c.right())
			}
			done()
		}
	}
}

// A picture that was read completely and has other bytes is given up although
// the request of the chapters ended with the last byte.
func TestOtherBytesCountAfterRequestEndedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	file := newKindFile(v, chapterArtKind)
	for _, other := range []bool{false, true} {
		v.restart(time.Hour)
		d := v.g.delivery
		d.hint = nil
		catMust(t, os.WriteFile(file.path, file.raw, file.mode))
		base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
		meta := v.meta(base)
		feed, _ := d.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), time.Hour)
		if allowed, e := file.checks(feed)(feed); !allowed || e != nil {
			t.Fatal(allowed, e)
		}
		if other {
			raw := bytes.Clone(file.raw)
			raw[len(raw)-1] ^= 1
			catMust(t, os.WriteFile(file.path, raw, file.mode))
		}
		d.mu.Lock()
		d.changes.reset()
		d.verified = rssEvidenceCache[rssDigestKey, rssDigestEvidence]{limit: d.verified.limit}
		d.mu.Unlock()
		claim, e := companionClaim(base, v.r.catalogue, v.id, file.id)
		catMust(t, e)
		dir, e := d.extraFolder(base, v.id, file.id)
		catMust(t, e)
		f, e := d.openExtra(dir, v.id, file.id, claim.hash, claim.size)
		dir.Close()
		catMust(t, e)
		var stat unix.Stat_t
		catMust(t, unix.Fstat(int(f.file.Fd()), &stat))
		d.mu.Lock() // another request is reading it
		d.partial[rssDigestKey{f.id, claim.hash}] = &rssDigestProgress{rssDigestEvidence: rssDigestEvidence{stat, f.change}, hash: sha256.New(), busy: true}
		d.mu.Unlock()
		e = d.verifyPicture(endsIn{base, "verifyAlone"}, nil, v.id, f, claim)
		f.close()
		if want := map[bool]error{false: context.Canceled, true: errRSSDigestMismatch}[other]; !errors.Is(e, want) {
			t.Error("other bytes:", other, e)
		}
		d.mu.Lock()
		look, _ := d.looks.get(file.id)
		d.mu.Unlock()
		if look.rejected != other {
			t.Error("other bytes:", other, "given up:", look.rejected)
		}
		done()
	}
}

// An older version of an extra takes the place of one that is damaged, not of
// one that can't be looked at, whether a verification has met it or not.
func TestOlderVersionOnlyForDamagedOneNative(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, c := range []struct{ kind, item, path, link string }{
		{"transcript", versionTranscript, "/transcript.txt", "<podcast:transcript "},
		{"chapters", versionChaptersItem, "/chapters.json", "<podcast:chapters "},
		{"chapter-art", versionChaptersItem, "/picture", `"img":`},
		{"artwork", versionImageItem("1"), "", "<itunes:image "},
	} {
		f := newVersionFixture(t, c.item)
		version := "1"
		f.body = func(path string) string {
			switch {
			case path == "/audio.mp3":
				return string(raw)
			case path == "/picture" && c.kind == "chapter-art":
				return versionPicture(version)
			case path == "/picture":
				return versionPicture("1")
			case path == "/chapters.json" && c.kind == "chapter-art":
				return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter","img":"https://example.invalid/picture"}]}`
			case strings.HasPrefix(path, "/image-"):
				return versionPicture(strings.TrimPrefix(path, "/image-"))
			case path == "/chapters.json":
				return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter ` + version + `"}]}`
			}
			return "Synthetic transcript " + version
		}
		j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
		f.fetch(t)
		version = "2"
		if c.kind == "artwork" {
			f.accept(t, versionImageItem(version))
		}
		f.fetch(t)
		ids := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind=? AND state='retained' ORDER BY rowid`, c.kind)
		if len(ids) != 2 {
			t.Fatal(c.kind, "versions", len(ids))
		}
		g := newRSSNativeTLS(t, f.r)
		g.delivery.hint = nil
		g.action(t, "/settings/distribution", "enable", "", 303)
		page := "/podcasts/" + publicID(testPodcastID) + "/distribution"
		g.action(t, page, "enable", "", 303)
		credential := g.action(t, page, "create", "", 200)
		listed := func(want string) {
			t.Helper()
			code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", credential, nil, nil)
			if c.kind == "chapter-art" && code == 200 {
				document := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='chapters'`)
				code, _, body = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+document[0], credential, nil, nil)
			}
			if code != 200 || bytes.Contains(body, []byte(c.link)) != (want != "") || want != "" && !bytes.Contains(body, []byte("/asset/"+want+`"`)) {
				t.Errorf("%s: %d, wanted %q of %v: %s", c.kind, code, want, ids, body)
			}
		}
		requested := func(want int) {
			t.Helper()
			if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+ids[1], credential, nil, nil); code != want {
				t.Errorf("%s: request %d, wanted %d", c.kind, code, want)
			}
		}
		verified := func(want string) {
			t.Helper()
			if status, _, e := verifyCompanion(t.Context(), f.r, testPodcastID, ids[1], maxRetainedCompanionBytes); status != want {
				t.Errorf("%s: %s, wanted %s: %v", c.kind, status, want, e)
			}
		}
		offered := func(want string) {
			t.Helper()
			page, e := readEpisodeInspection(t.Context(), f.r.catalogue, testPodcastID, f.strings(t, `SELECT episode_id FROM companion_assets WHERE asset_id=?`, ids[1])[0], "", ids[1])
			catMust(t, e)
			if a := page.Materials[0]; !strings.HasPrefix(a.Distribution, want) || (a.Selection == "") != (want == "Not offered") {
				t.Errorf("%s: %q, %q, wanted %q", c.kind, a.Distribution, a.Selection, want)
			}
		}
		listed(ids[1])
		current := testCompanionPath(t, f.r, ids[1])
		good, e := os.ReadFile(current)
		catMust(t, e)
		other := bytes.Clone(good)
		other[len(other)-1] ^= 1
		for _, met := range []bool{false, true} {
			catMust(t, os.Chmod(current, 0))
			if met {
				verified("unreadable")
			}
			listed("")
			requested(503)
			catMust(t, os.Chmod(current, 0600))
			listed(ids[1])
			requested(200)
			if met {
				offered("Offered whenever")
			} else {
				offered("Can be offered")
			}
			catMust(t, os.WriteFile(current, other, 0600))
			if met {
				verified("mismatch")
			}
			if c.kind == "artwork" && !met {
				listed("") // an older picture is chosen only after a verification
			} else {
				listed(ids[0])
			}
			requested(404)
			if met {
				offered("Not offered")
			}
			catMust(t, os.WriteFile(current, good, 0600))
			if met {
				verified("verified")
			}
			listed(ids[1])
		}
	}
}

// An extra that a verification could not read is still kept, so a move to
// another feed address replaces it only when that is wanted.
func TestMoveKeepsUnreadExtraNative(t *testing.T) {
	f := newVersionFixture(t, versionTranscript)
	f.body = func(string) string { return "Synthetic transcript" }
	f.fetch(t)
	id := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='transcript' AND state='retained'`)[0]
	file := testCompanionPath(t, f.r, id)
	for _, c := range []struct {
		status, content string
		mode            os.FileMode
		kept            bool
	}{
		{"verified", "Synthetic transcript", 0600, true},
		{"unreadable", "Synthetic transcript", 0, true},
		{"mismatch", "Synthetic transcripT", 0600, false},
	} {
		catMust(t, os.Chmod(file, 0600))
		catMust(t, os.WriteFile(file, []byte(c.content), 0600))
		catMust(t, os.Chmod(file, c.mode))
		status, _, e := verifyCompanion(t.Context(), f.r, testPodcastID, id, maxRetainedCompanionBytes)
		if status != c.status {
			t.Fatal(status, e)
		}
		undone := errors.New("undone")
		e = f.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
			var a companionAsset
			var episode, key, other string
			if e := tx.QueryRow(`SELECT recognition_key,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation FROM companion_declarations WHERE current_id=?`, id).Scan(&key, &a.podcast, &episode, &a.kind, &a.locator, &a.mime, &a.language, &a.source, &a.generation); e != nil {
				return e
			}
			a.episode = episode
			a.source++
			if e := recordExternalDeclaration(t.Context(), tx, key, a, "", true); e != nil {
				return e
			}
			a.locator += "-moved"
			other = companionRecognitionKey(a.podcast, a.episode, a.kind, a.locator, a.mime, a.language, "")
			if e := recordExternalDeclaration(t.Context(), tx, other, a, "", true); e != nil {
				return e
			}
			var waits, deferred bool
			if e := tx.QueryRow(`SELECT (SELECT next_at>0 FROM companion_declarations WHERE recognition_key=?),(SELECT migration_deferred FROM companion_declarations WHERE recognition_key=?)`, key, other).Scan(&waits, &deferred); e != nil {
				return e
			}
			if waits != c.kept || deferred != c.kept {
				t.Errorf("%s: known address waits %v, new address waits %v", c.status, waits, deferred)
			}
			return undone
		})
		if !errors.Is(e, undone) {
			t.Fatal(e)
		}
	}
}

func versionImageItem(version string) string {
	return `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/image-` + version + `"/>`
}

// An episode whose recording could not be read when it was verified no longer
// holds up the feed. A request of it is answered with what is found then.
func TestUnreadEpisodeAfterVerificationNative(t *testing.T) {
	v := newCheckedArchive(t)
	file := newKindFile(v, "recording")
	answers := func(when string, feed, listed bool, media int) {
		t.Helper()
		body := v.list()
		code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+"/media/"+file.id, v.credential, nil, nil)
		if (body != "later") != feed || strings.Contains(body, file.id) != listed || code != media {
			t.Error(when, "feed:", body != "later", "listed:", strings.Contains(body, file.id), "request:", code)
		}
	}
	verified := func(want string) {
		t.Helper()
		if status, _, e := verifyCatalogueEpisode(t.Context(), v.r, v.id, file.id, maxEpisodeBytes); status != want {
			t.Error(status, "instead of", want, e)
		}
	}
	answers("good", true, true, 200)
	catMust(t, os.Chmod(file.path, 0))
	verified("unreadable")
	answers("unreadable", true, false, 503)
	catMust(t, os.Chmod(file.path, file.mode))
	answers("readable again", true, false, 200)
	verified("verified")
	answers("verified again", true, true, 200)
	catMust(t, os.Remove(file.path))
	verified("missing")
	answers("missing", true, false, 404)
}

// A small text that is read completely and has other bytes is damaged, also if
// nothing else says that the file has changed. Then it is no longer listed.
func TestOtherBytesWithoutChangeNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	for _, kind := range []string{transcriptKind, chaptersKind} {
		var file struct{ id, hash string }
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT asset_id,a.sha256 FROM companion_assets a JOIN delivery_checks ON object_id=asset_id WHERE kind=? AND state='retained' LIMIT 1`, kind).Scan(&file.id, &file.hash)
		}))
		get := func() int {
			code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+"/asset/"+file.id, v.credential, nil, nil)
			return code
		}
		if code := get(); code != 200 || !strings.Contains(v.list(), file.id) {
			t.Fatal(kind, code)
		}
		for _, reads := range []bool{true, false} {
			d := v.g.delivery
			d.hint = nil
			p, e := d.openCompanionFilePresentation(t.Context(), v.r, v.id, file.id, nil)
			catMust(t, e)
			catMust(t, d.verify(t.Context(), p.f, p.hash))
			if !reads {
				unreadable(t, p.f.file)
			}
			// The disk returns other bytes in a file whose state is the same.
			hash := strings.Repeat("0", 64)
			d.mu.Lock()
			known, _ := d.verified.get(rssDigestKey{p.f.id, p.hash})
			d.verified.put(rssDigestKey{p.f.id, hash}, known)
			d.mu.Unlock()
			intact := p.hash
			p.hash = hash
			noted := 0
			d.hint = func(context.Context, verificationHint) { noted++ }
			_, _, e = d.qualifyCompanionFile(t.Context(), p, io.Discard, "")
			d.mu.Lock()
			_, trusted := d.verified.get(rssDigestKey{p.f.id, hash})
			look, _ := d.looks.get(file.id)
			d.mu.Unlock()
			if reads != errors.Is(e, errRSSDigestMismatch) || reads != refused(e) || reads != look.rejected || reads == trusted || reads != (noted == 1) {
				t.Error(kind, "read:", reads, e, "given up:", look.rejected, "trusted:", trusted, "noted:", noted)
			}
			p.f.close()
			d.hint = nil
			if code := get(); code != 200 || !strings.Contains(v.list(), file.id) || intact != file.hash {
				t.Error(kind, "not back", code)
			}
		}
	}
}

// Nobody waits long for the catalogue to have a file verified, and not at all
// when PodCairn stops.
func TestFindingDoesNotWaitForCatalogueNative(t *testing.T) {
	v := newCheckedArchive(t)
	d, c := v.g.delivery, v.r.catalogue
	d.hint = (&archiveScheduler{app: &App{Roots: v.r}, rssHintsEnabled: true, verifyInterval: time.Hour}).enqueueRSSHint
	for _, stops := range []bool{false, true} {
		if stops {
			d.cancel()
		}
		c.mu.Lock()
		start := time.Now()
		d.rejectFile(verificationClassCompanion, v.id, "file", strings.Repeat("a", 64), 5, foundAt{}, 1)
		waited := time.Since(start)
		c.mu.Unlock()
		if waited > 5*time.Second || stops && waited > time.Second/2 {
			t.Error("stops:", stops, "waited", waited)
		}
	}
}

// A picture that takes too much work is examined once, one whose check met a
// program fault again.
func TestPictureResultIsKeptNative(t *testing.T) {
	v := newCheckedArchive(t)
	for i, c := range []struct {
		e    error
		want int
	}{{errCover, 1}, {errCoverWork, 1}, {fmt.Errorf("%w: %w", errCover, errCheckFault), 2}} {
		ctx := v.r.withPictureResults(t.Context(), v.id)
		n := 0
		for range 2 {
			if e := checkPicture(ctx, pictureServable, strings.Repeat(fmt.Sprint(i), 64), errCover, func() error { n++; return c.e }); !errors.Is(e, errCover) {
				t.Error(c.e, e)
			}
		}
		if n != c.want {
			t.Error(c.e, "examined", n)
		}
	}
}

// Audio that can't be looked at is left out without a word about its content.
func TestUnreadRecordingHasNoReasonNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	file := newKindFile(v, audioKind)
	v.restart(time.Hour)
	d := v.g.delivery
	d.hint = nil
	catMust(t, os.WriteFile(file.path, file.raw, file.mode))
	base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
	defer done()
	item, e := d.episode(base, v.id, file.id)
	catMust(t, e)
	item.id, item.name, item.stamp, item.format = file.object, file.object, "", "mp3"
	for _, c := range []struct {
		name  string
		wrong func() error
		fits  func(error) bool
	}{
		{"good", func() error { return nil }, func(e error) bool { return e == nil }},
		{"unreadable", func() error { return os.Chmod(file.path, 0) }, unseen},
		{"missing", func() error { return os.Remove(file.path) }, func(e error) bool { return errors.Is(e, unix.ENOENT) && !unseen(e) }},
		{"other bytes", func() error {
			raw := bytes.Clone(file.raw)
			raw[len(raw)-1] ^= 1
			return os.WriteFile(file.path, raw, file.mode)
		}, func(e error) bool { return errors.Is(e, errRSSDigestMismatch) }},
	} {
		catMust(t, c.wrong())
		var noted atomic.Bool
		withheld, e := d.otherRecordingWithheld(context.WithValue(base, leftOutNowKey{}, &noted), v.id, item)
		if e != nil || !c.fits(withheld) || noted.Load() != (c.name == "unreadable") {
			t.Error(c.name, withheld, e)
		}
	}
}

// A stored result doesn't list an extra that the last verification could not
// read, not even in a feed that has no time left to look at files.
func TestUnreadExtraNeedsLookNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	for _, kind := range []string{transcriptKind, chaptersKind, artworkKind, chapterArtKind} {
		func() {
			file := newKindFile(v, kind)
			if kind == transcriptKind { // the first one is not in the feed
				for _, id := range feedAssets(t, v, kind) {
					if strings.Contains(first, id) {
						file.id, file.path = id, filepath.Join(file.folder, companionFilename(id))
					}
				}
			}
			look := time.Duration(0)
			listed := func() bool {
				page := v.list()
				if kind == chapterArtKind {
					var parent string
					catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
						return q.QueryRowContext(t.Context(), `SELECT parent_id FROM companion_assets WHERE asset_id=?`, file.id).Scan(&parent)
					}))
					base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
					defer done()
					meta := v.meta(base)
					ctx, _ := v.g.delivery.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), look)
					var key string
					catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
						return q.QueryRowContext(t.Context(), `SELECT recognition_key FROM companion_declarations WHERE current_id=?`, file.id).Scan(&key)
					}))
					id, e := v.g.delivery.qualifiedChapterArtwork(ctx, v.id, parent, key)
					if e != nil && !unseen(e) && !refused(e) {
						t.Fatal(e)
					}
					return id == file.id
				}
				return strings.Contains(page, file.id)
			}
			verified := func(want string) {
				t.Helper()
				if status, _, e := verifyCompanion(t.Context(), v.r, v.id, file.id, maxRetainedCompanionBytes); status != want {
					t.Fatal(kind, status, e)
				}
			}
			ready := func() feedReadiness {
				t.Helper()
				s, e := v.g.delivery.feedReadiness(t.Context(), v.id)
				catMust(t, e)
				return s
			}
			before := ready()
			if !listed() || before.Extras != before.CheckedExtras {
				t.Fatal(kind, "not listed at first", before)
			}
			catMust(t, os.Chmod(file.path, 0))
			verified("unreadable")
			for _, restarted := range []bool{false, true} {
				if restarted {
					v.restart(0)
				}
				v.g.delivery.feedLook = 0
				if listed() {
					t.Error(kind, "listed without a look, restarted", restarted)
				}
				if s := ready(); s.Extras != before.Extras || s.CheckedExtras != before.CheckedExtras-1 {
					t.Error(kind, "counted as checked", s)
				}
			}
			catMust(t, os.Chmod(file.path, file.mode))
			if !listed() {
				t.Error(kind, "not listed after a look")
			}
			verified("verified")
			v.restart(0)
			if !listed() || v.list() != first || ready().CheckedExtras != before.CheckedExtras {
				t.Error(kind, "not as before")
			}
			catMust(t, os.Rename(file.path, file.path+"-away"))
			look = time.Hour
			v.restart(look)
			log := captureFaultLog(t)
			if listed() || !strings.Contains(log.String(), "item="+kind+" reason=file-missing") {
				t.Error(kind, "missing file", log.String())
			}
			catMust(t, os.Rename(file.path+"-away", file.path))
			v.restart(look)
			if !listed() {
				t.Error(kind, "not listed when it is back")
			}
		}()
	}
}

func feedAssets(t *testing.T, v *checkedArchive, kind string) (ids []string) {
	t.Helper()
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) (e error) {
		ids, e = companionIDs(t.Context(), q, `SELECT a.asset_id FROM delivery_checks c JOIN companion_assets a ON a.asset_id=c.object_id JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.kind=? AND a.state='retained'`, kind)
		return e
	}))
	return ids
}

// If the current version is damaged, one of the older ones that can't be read
// doesn't keep a still older one from taking its place.
func TestFallbackPassesUnreadVersionNative(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, c := range []struct{ kind, item string }{
		{"transcript", versionTranscript}, {"chapters", versionChaptersItem}, {"chapter-art", versionChaptersItem},
	} {
		f := newVersionFixture(t, c.item)
		version := "1"
		f.body = func(path string) string {
			switch {
			case path == "/audio.mp3":
				return string(raw)
			case path == "/picture" && c.kind == "chapter-art":
				return versionPicture(version)
			case path == "/picture":
				return versionPicture("1")
			case path == "/chapters.json" && c.kind == "chapter-art":
				return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter","img":"https://example.invalid/picture"}]}`
			case path == "/chapters.json":
				return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter ` + version + `"}]}`
			}
			return "Synthetic transcript " + version
		}
		j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
		for _, version = range []string{"1", "2", "3"} {
			f.fetch(t)
		}
		g := newRSSNativeTLS(t, f.r)
		g.delivery.hint = nil
		g.action(t, "/settings/distribution", "enable", "", 303)
		page := "/podcasts/" + publicID(testPodcastID) + "/distribution"
		g.action(t, page, "enable", "", 303)
		credential := g.action(t, page, "create", "", 200)
		ids := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind=? AND state='retained'`, c.kind)
		listed := func() string {
			t.Helper()
			code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", credential, nil, nil)
			if c.kind == "chapter-art" && code == 200 {
				document := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='chapters'`)
				code, _, body = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+document[0], credential, nil, nil)
			}
			if code != 200 {
				t.Fatal(c.kind, code)
			}
			for _, id := range ids {
				if bytes.Contains(body, []byte("/asset/"+id+`"`)) {
					return id
				}
			}
			return ""
		}
		// The versions in the order in which they take each other's place.
		var order []string
		for range 3 {
			id := listed()
			if id == "" || slices.Contains(order, id) || len(ids) != 3 {
				t.Fatal(c.kind, "versions", order, id, len(ids))
			}
			order = append(order, id)
			catMust(t, os.Rename(testCompanionPath(t, f.r, id), testCompanionPath(t, f.r, id)+"-away"))
		}
		if id := listed(); id != "" {
			t.Fatal(c.kind, "a missing file is listed", id)
		}
		for _, id := range order[1:] {
			catMust(t, os.Rename(testCompanionPath(t, f.r, id)+"-away", testCompanionPath(t, f.r, id)))
		}
		// Passing over a version that can't be read leaves the podcast unfinished.
		prepared := func() bool {
			d := g.delivery
			d.preparation.mu.Lock()
			d.preparation.finished = map[string]unchecked{}
			d.preparation.mu.Unlock()
			d.preparePodcast(testPodcastID, nil)
			s, e := d.feedReadiness(t.Context(), testPodcastID)
			catMust(t, e)
			if s.looked != s.Ready() || !s.looked && len(s.open.files) == 0 != s.Missed() {
				t.Errorf("%s: %+v", c.kind, s)
			}
			return s.looked
		}
		for _, stored := range []bool{false, true} {
			catMust(t, os.Chmod(testCompanionPath(t, f.r, order[1]), 0))
			if stored {
				for i, want := range []string{"missing", "unreadable"} {
					if status, _, e := verifyCompanion(t.Context(), f.r, testPodcastID, order[i], maxRetainedCompanionBytes); status != want {
						t.Fatal(status, e)
					}
				}
			}
			if id := listed(); id != order[2] {
				t.Errorf("%s: %q instead of %q of %v, verified %v", c.kind, id, order[2], order, stored)
			}
			if prepared() {
				t.Errorf("%s counts as looked at, verified %v", c.kind, stored)
			}
			catMust(t, os.Chmod(testCompanionPath(t, f.r, order[1]), 0600))
			if id := listed(); id != order[1] {
				t.Errorf("%s: %q instead of %q of %v, verified %v", c.kind, id, order[1], order, stored)
			}
			if !prepared() {
				t.Errorf("%s is never finished, verified %v", c.kind, stored)
			}
		}
	}
}

// The log says why the file of an extra was refused when it was opened.
func TestRefusedExtraHasReasonNative(t *testing.T) {
	for reason, wrong := range map[string]func(string) error{
		"file-missing":  os.Remove,
		"file-mismatch": func(path string) error { return os.Truncate(path, 1) },
		"unsafe-path":   func(path string) error { return os.Chmod(path, 0666) },
	} {
		f := newVersionFixture(t, versionTranscript)
		raw, e := os.ReadFile("testdata/media/plain.mp3")
		catMust(t, e)
		f.body = func(path string) string {
			if path == "/audio.mp3" {
				return string(raw)
			}
			return "Synthetic transcript"
		}
		j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
		f.fetch(t)
		g := newRSSNativeTLS(t, f.r)
		g.delivery.hint = nil
		g.action(t, "/settings/distribution", "enable", "", 303)
		page := "/podcasts/" + publicID(testPodcastID) + "/distribution"
		g.action(t, page, "enable", "", 303)
		credential := g.action(t, page, "create", "", 200)
		id := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='transcript' AND state='retained'`)[0]
		catMust(t, wrong(testCompanionPath(t, f.r, id)))
		log := captureFaultLog(t)
		if code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", credential, nil, nil); code != 200 || bytes.Contains(body, []byte(id)) {
			t.Error(reason, code)
		}
		if out := log.String(); !strings.Contains(out, "item=transcript reason="+reason) {
			t.Errorf("%s: %q", reason, out)
		}
		if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, credential, nil, nil); code != 404 {
			t.Error(reason, "request", code)
		}
	}
}

// losesFile makes the reads of a digest fail, although the file can be opened
// and has not changed. Others may ask at the same time whether they are to stop.
type losesFile struct {
	context.Context
	path string
	n    *int
}

func (l losesFile) Err() error {
	callers := make([]uintptr, 8)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	for more := true; more; {
		var f runtime.Frame
		if f, more = frames.Next(); strings.HasSuffix(f.Function, ".verifyStep") || strings.HasSuffix(f.Function, ".digestIntentFileBounded") {
			*l.n += lostFile(l.path)
			break
		}
	}
	return l.Context.Err()
}

// What was found out about an extra before a verification could not read it no
// longer counts, even if the file can be opened and is as it was. Somebody has
// to read it again first.
func TestUnreadExtraIsReadAgainNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	defer faultProbe.Store(nil)
	for _, kind := range []string{transcriptKind, chaptersKind, artworkKind, chapterArtKind} {
		file := newKindFile(v, kind)
		for _, id := range feedAssets(t, v, kind) {
			if strings.Contains(first, id) {
				file.id, file.path = id, filepath.Join(file.folder, companionFilename(id))
			}
		}
		path, e := filepath.EvalSymlinks(file.path)
		catMust(t, e)
		file.path = path
		// passes makes a feed, or checks the picture of a chapter for one.
		passes := func(look time.Duration, lost bool) (ok bool, n int) {
			v.g.delivery.feedLook = look
			if lost {
				probe := func(string) { n += lostFile(path) }
				faultProbe.Store(&probe)
				defer faultProbe.Store(nil)
			}
			if kind != chapterArtKind {
				return strings.Contains(v.list(), file.id), n
			}
			base, done := withMetadataScope(v.r.withPictureResults(t.Context(), v.id))
			defer done()
			meta := v.meta(base)
			ctx, checks := v.g.delivery.withFeedChecks(base, v.id, &meta, archiveProofContext(&meta), look)
			if checks.unopenedExtra(ctx, file.id, file.hash, pictureFacts) {
				return true, n
			}
			if lost {
				ctx = losesFile{ctx, path, &n}
			}
			e := v.g.delivery.chapterPicture(ctx, checks, v.id, file.id, file.hash)
			if e != nil && !unseen(e) {
				t.Fatal(kind, e)
			}
			v.stored()
			return e == nil, n
		}
		verify := func(ctx context.Context, want string) {
			t.Helper()
			if status, _, e := verifyCompanion(ctx, v.r, v.id, file.id, maxRetainedCompanionBytes); e != nil || status != want {
				t.Fatal(kind, status, e)
			}
		}
		for _, restarted := range []bool{false, true} {
			for _, look := range []time.Duration{0, time.Hour} {
				if ok, _ := passes(look, false); !ok {
					t.Fatal(kind, "not listed at first")
				}
				before, e := v.g.delivery.feedReadiness(t.Context(), v.id)
				catMust(t, e)
				n := 0
				verify(losesFile{t.Context(), path, &n}, "unreadable")
				if n == 0 {
					t.Fatal(kind, "the verification was not disturbed")
				}
				if s, e := v.g.delivery.feedReadiness(t.Context(), v.id); e != nil || s.CheckedExtras != before.CheckedExtras-1 {
					t.Error(kind, "counted as checked", e, s)
				}
				if restarted {
					v.restart(look)
				}
				for range 2 {
					if ok, n := passes(look, true); ok || n == 0 {
						t.Error(kind, "listed without a read, restarted", restarted, "look", look, "reads", n)
					}
				}
				if ok, _ := passes(look, false); !ok {
					t.Error(kind, "not listed after a read, restarted", restarted, "look", look)
				}
				// This read is a result again, even before the next verification.
				if ok, n := passes(0, true); !ok || n != 0 {
					t.Error(kind, "the new result does not count", n)
				}
				if s, e := v.g.delivery.feedReadiness(t.Context(), v.id); e != nil || s.CheckedExtras != before.CheckedExtras {
					t.Error(kind, "not counted as checked again", e, s)
				}
				verify(t.Context(), "verified")
			}
		}
	}
	if v.list() != first {
		t.Error("the feed is not as before")
	}
}

// Results of before stay ended if the process ends before that is saved, and if
// an earlier version left them.
func TestUnreadExtraEndsStoredResultNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	var ids []string
	for _, id := range feedAssets(t, v, transcriptKind) {
		if strings.Contains(first, id) {
			ids = append(ids, id)
		}
	}
	v.write(`INSERT INTO companion_file_observations(asset_id,status,checked_at) SELECT value,'unreadable',1 FROM json_each(?) WHERE true ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=NULL,status='unreadable'`, `["`+strings.Join(ids, `","`)+`"]`)
	v.restart(0)
	v.stored()
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		var n int
		if e := q.QueryRowContext(t.Context(), `SELECT count(*) FROM delivery_checks WHERE object_id IN (SELECT value FROM json_each(?))`, `["`+strings.Join(ids, `","`)+`"]`).Scan(&n); e != nil || n != 0 || len(ids) == 0 {
			t.Error("results left", n, ids, e)
		}
		return nil
	}))
	if v.list() != first {
		t.Error("not listed after a read")
	}
}

// The log also says why chapters from the feed itself are left out.
func TestRefusedInlineChaptersHaveReasonNative(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	f := newVersionFixture(t, `<psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00" title="Synthetic"/></psc:chapters>`)
	f.body = func(string) string { return string(raw) }
	j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
	g := newRSSNativeTLS(t, f.r)
	g.delivery.hint = nil
	g.action(t, "/settings/distribution", "enable", "", 303)
	page := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, page, "enable", "", 303)
	credential := g.action(t, page, "create", "", 200)
	for _, bad := range []bool{false, true} {
		if bad {
			body := []byte(`{"version":"1.2","chapters":[{"start":"nonsense","title":"x"}]}`)
			catMust(t, f.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE companion_assets SET body=?,sha256=? WHERE kind='chapters'`, body, catalogueDigest(body))
				return e
			}))
		}
		log := captureFaultLog(t)
		code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", credential, nil, nil)
		if code != 200 || bytes.Contains(body, []byte("<podcast:chapters")) == bad || strings.Contains(log.String(), "item=chapters reason=") != bad {
			t.Error(bad, code, log.String())
		}
	}
}

// checkedFeed turns private RSS on for the podcast of a fixture and returns its
// feed whenever it is asked for.
func (f *versionFixture) checkedFeed(t *testing.T) (g *rssTestGateway, credential rssTestCredential, feed func() string) {
	t.Helper()
	g = newRSSNativeTLS(t, f.r)
	g.delivery.hint = nil
	g.action(t, "/settings/distribution", "enable", "", 303)
	page := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, page, "enable", "", 303)
	credential = g.action(t, page, "create", "", 200)
	return g, credential, func() string {
		t.Helper()
		code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", credential, nil, nil)
		if code != 200 {
			t.Fatal(code)
		}
		return string(body)
	}
}

// The first version that can be chosen is not always the current one, whether
// its declaration is known or not. Only the current one leaves nothing else to
// choose while it can't be read.
func TestFallbackKnowsCurrentVersionNative(t *testing.T) {
	f, order := chapterVersions(t, versionChaptersItem)
	_, _, feed := f.checkedFeed(t)
	shown := func(want int) {
		t.Helper()
		got, body := -1, feed()
		for i, id := range order {
			if strings.Contains(body, "/asset/"+id+`"`) {
				got = i
			}
		}
		if got != want {
			t.Errorf("version %d instead of %d", got, want)
		}
	}
	mode := func(version int, mode os.FileMode) {
		catMust(t, os.Chmod(testCompanionPath(t, f.r, order[version]), mode))
	}
	shown(0)
	mode(0, 0)
	shown(-1)
	mode(0, 0600)
	catMust(t, f.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		if _, e := tx.Exec(`DELETE FROM companion_version_links WHERE asset_id IN (?,?)`, order[1], order[2]); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO companion_file_observations(asset_id,status,checked_at) VALUES(?,'missing',1)`, order[0])
		return e
	}))
	shown(1)
	mode(1, 0)
	shown(2)
	mode(2, 0)
	shown(-1)
	mode(2, 0600)
	mode(1, 0600)
	shown(1)
}

// Notes and chapters from the feed itself have no declaration at all.
func TestInlineVersionPlace(t *testing.T) {
	f, chapters := chapterVersions(t, `<description>Notes 1</description>`, `<description>Notes 2</description>`, `<description>Notes 3</description>`)
	notes := f.strings(t, `SELECT asset_id FROM companion_assets a WHERE kind='notes' AND `+companionRoleSQL("a")+`='description' ORDER BY generation DESC`)
	if len(notes) != 3 || len(chapters) != 3 {
		t.Fatal(len(notes), len(chapters))
	}
	for _, ids := range [][]string{notes, chapters} {
		for i, id := range ids {
			var a companionRSSRef
			catMust(t, f.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT asset_id,kind,generation,CASE WHEN mime='text/html' THEN 0 ELSE 1 END,`+companionRoleSQL("a")+` FROM companion_assets a WHERE asset_id=?`, id).Scan(&a.id, &a.kind, &a.generation, &a.priority, &a.role)
			}))
			current, first, e := companionVersionPlace(t.Context(), f.r.catalogue, testPodcastID, f.strings(t, `SELECT episode_id FROM episodes`)[0], a)
			if e != nil || current || first != (i == 0) {
				t.Error(a.kind, i, current, first, e)
			}
		}
	}
}

// chapterVersions archives three versions of the chapters of an episode, and
// returns them in the order in which they take each other's place.
func chapterVersions(t *testing.T, items ...string) (*versionFixture, []string) {
	t.Helper()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	if len(items) == 3 {
		for i := range items {
			items[i] += fmt.Sprintf(`<psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00" title="Chapter %d"/></psc:chapters>`, i)
		}
	}
	f := newVersionFixture(t, items[0])
	version := 0
	f.body = func(path string) string {
		if path == "/audio.mp3" {
			return string(raw)
		}
		return fmt.Sprintf(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter %d"}]}`, version)
	}
	j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
	for version = range 3 {
		if version > 0 && len(items) == 3 {
			f.accept(t, items[version])
		}
		f.fetch(t)
	}
	ids := f.strings(t, `SELECT a.asset_id FROM companion_assets a WHERE a.kind='chapters' AND a.state='retained' ORDER BY EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=a.asset_id) DESC,a.generation DESC,a.asset_id`)
	if len(ids) != 3 {
		t.Fatal("versions", len(ids))
	}
	return f, ids
}

// The log also says why something in the database is left out, and only when a
// feed leaves it out.
func TestLeftOutPartsHaveReasonNative(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	f := newVersionFixture(t, `<description>Synthetic notes</description>`+versionChaptersItem+`<psc:chapters xmlns:psc="http://podlove.org/simple-chapters" version="1.2"><psc:chapter start="00:00:00" title="Inline"/></psc:chapters>`)
	f.body = func(path string) string {
		switch path {
		case "/audio.mp3":
			return string(raw)
		case "/chapters.json":
			return `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Chapter","img":"https://example.invalid/picture"}]}`
		}
		return versionPicture("1")
	}
	j, e := nextCatalogueJob(t.Context(), f.r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(t.Context(), f.r, f.client, j))
	f.fetch(t)
	g, credential, feed := f.checkedFeed(t)
	feed()
	catMust(t, f.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET body=CAST(body||' ' AS BLOB) WHERE storage_kind='inline'`)
		return e
	}))
	log := captureFaultLog(t)
	feed()
	for _, want := range []string{`item="show notes" reason=`, "item=chapters reason=file-mismatch"} {
		if !strings.Contains(log.String(), want) {
			t.Error("not logged:", want, log.String())
		}
	}
	// A request of the chapters alone leaves the picture out without a word
	// about the feed.
	document := f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='chapters' AND storage_kind='file'`)[0]
	catMust(t, os.Remove(testCompanionPath(t, f.r, f.strings(t, `SELECT asset_id FROM companion_assets WHERE kind='chapter-art'`)[0])))
	log = captureFaultLog(t)
	if code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+document, credential, nil, nil); code != 200 || bytes.Contains(body, []byte(`"img"`)) {
		t.Error(code, string(body))
	}
	if strings.Contains(log.String(), "left out of the private feed") {
		t.Error("logged for a request:", log.String())
	}
}
