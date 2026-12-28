package podcairn

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	if _, _, e = d.qualifyCompanionFile(t.Context(), p, io.Discard, ""); !refused(e) && !errors.Is(e, errRSSVerificationIncomplete) {
		t.Fatal("not refused:", e)
	}
	d.rejectUnverified(t.Context(), verificationClassCompanion, v.id, id, p.hash, p.f.size, errAcquisitionHeld)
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
