package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// useWith takes the results of the podcast as a feed does whose time for
// looking at files is used up.
func (v *checkedArchive) useWith(ctx context.Context, meta *PodcastMeta, contextKey string) *feedChecks {
	v.t.Helper()
	_, checks := v.g.delivery.withFeedChecks(ctx, v.id, meta, contextKey, 0)
	if checks == nil {
		v.t.Fatal("no results")
	}
	return checks
}

func (v *checkedArchive) use() *feedChecks {
	v.t.Helper()
	var meta PodcastMeta
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) (e error) {
		if meta, e = catalogueMeta(v.t.Context(), q, v.id); e == nil {
			e = v.r.catalogue.classify(v.t.Context(), q, v.id, &meta)
		}
		return e
	}))
	return v.useWith(v.t.Context(), &meta, archiveProofContext(&meta))
}

// episode is one of the podcast with a stored result.
func (v *checkedArchive) episode() (id string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT object_id FROM delivery_checks JOIN episodes ON episode_id=object_id LIMIT 1`).Scan(&id)
	}))
	return id
}

// row is what is stored for a file.
func (v *checkedArchive) row(id string) (hash string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT coalesce(max(sha256),'') FROM delivery_checks WHERE object_id=?`, id).Scan(&hash)
	}))
	return hash
}

// watched is an open file whose changes are noticed.
func (v *checkedArchive) watched(name string) *intentFile {
	v.t.Helper()
	dir, e := os.Open(privateTestDir(v.t, filepath.Join(v.t.TempDir(), "watched")))
	catMust(v.t, e)
	defer dir.Close()
	catMust(v.t, os.WriteFile(filepath.Join(dir.Name(), name), []byte(name), 0600))
	change, e := v.g.delivery.watchName(dir, name)
	catMust(v.t, e)
	return &intentFile{change: change}
}

func (v *feedChecks) take(id string, r fileResult, f *intentFile) {
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	v.accept(id, r, f)
}

func (v *feedChecks) uses(id string, r fileResult) bool { return v.skip(id, r.hash, r.facts, false) }

// block keeps the catalogue busy.
func (v *checkedArchive) block() (release func()) {
	v.t.Helper()
	held, end, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- v.r.catalogue.write(context.Background(), func(*sql.Tx) error { close(held); <-end; return nil })
	}()
	<-held
	return func() { v.t.Helper(); close(end); catMust(v.t, <-done) }
}

func soon(t *testing.T, what string, limit time.Duration, do func()) {
	t.Helper()
	start := time.Now()
	if do(); time.Since(start) > limit {
		t.Fatal(what, "took", time.Since(start))
	}
}

func syntheticResult(digit string) fileResult {
	return fileResult{hash: strings.Repeat(digit, 64), facts: strings.Repeat("0", 64), stamp: "1:1:1.1:1.1"}
}

// A file found missing or changed is listed by nobody any more: not by feeds
// that found it fit themselves, that are just deciding, or that began earlier.
// Work that has outlived its request says so like everybody else.
func TestRejectionReachesEveryFeedNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	id, d, rows := v.episode(), v.g.delivery, v.rows()
	stored := v.use().stored[id]
	feeds := []*feedChecks{v.use(), v.use()}
	feeds[0].take(id, stored, v.watched("own"))
	for _, feed := range feeds {
		if !feed.uses(id, stored) {
			t.Fatal("result not used")
		}
	}
	listed := make(chan bool)
	d.mu.Lock()
	for _, feed := range feeds {
		go func() { listed <- feed.uses(id, stored) }()
	}
	time.Sleep(50 * time.Millisecond) // both wait for their decision
	look, _ := d.looks.get(id)
	look.rejected = true
	d.setLook(v.id, id, look)
	d.mu.Unlock()
	if <-listed || <-listed {
		t.Fatal("listed although the file was rejected meanwhile")
	}
	d.looks.remove(id)

	request, end := context.WithCancel(context.WithValue(t.Context(), feedChecksKey{}, feeds[1]))
	end()
	late := feedChecksOf(withResultsOf(t.Context(), request))
	late.reject(id)
	for _, feed := range append(feeds, v.use()) {
		if feed.uses(id, stored) || feed.extraStamp(id, stored.hash, stored.facts) != "" {
			t.Fatal("a rejected file is still used")
		}
	}
	v.stored()
	if v.rows() != rows-1 || v.use().uses(id, stored) {
		t.Fatal("the stored result is left")
	}
	// Only a new look brings it back.
	if v.g.delivery.feedLook = 0; v.list() != first || v.rows() != rows {
		t.Fatal("the file was not looked at again")
	}
	if !feeds[1].uses(id, stored) {
		t.Fatal("a newer result doesn't count")
	}
}

// Both a missing file and other bytes end the use of a result, also if a
// download notices them and no feed has looked at the file.
func TestRefusedDownloadLeavesFeedNative(t *testing.T) {
	for name, change := range map[string]func(path string) error{
		"missing": os.Remove,
		"shorter": func(path string) error { return os.Truncate(path, 2000) },
		"other bytes": func(path string) error {
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			b[len(b)-1] ^= 1
			return os.WriteFile(path, b, 0640)
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := newCheckedArchive(t)
			v.t = t
			_ = v.list()
			id := v.episode()
			var folder, file string
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT p.folder_name,n.exact_name FROM episodes e JOIN podcasts p USING(podcast_id) JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=?`, id).Scan(&folder, &file)
			}))
			v.close()
			catMust(t, change(filepath.Join(v.media, folder, file)))
			v.open()
			v.g.delivery.feedLook = 0
			// Without a look, only a missing name is noticed.
			if n := strings.Count(v.list(), "<item>"); n != 5 && name != "missing" {
				t.Fatal("not listed as it was seen last", n)
			}
			if code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+"/media/"+id, v.credential, nil, nil); code == http.StatusOK {
				t.Fatal("changed file sent")
			}
			if n := strings.Count(v.list(), "<item>"); n != 4 || v.row(id) != "" {
				t.Fatal("still listed after a refused download", n)
			}
		})
	}
}

// A deletion that could not be saved stays queued, also until the end.
func TestRejectionSurvivesBusyCatalogueNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, rows, store := v.episode(), v.rows(), &v.r.results
	stored := v.use().stored[id]
	release := v.block()
	v.g.delivery.reject(v.id, id)
	limit, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if store.save(limit, v.r.catalogue) || store.empty() {
		t.Fatal("saved although the catalogue was busy")
	}
	release()
	if v.use().uses(id, stored) {
		t.Fatal("a rejected file came back")
	}
	v.restart(0) // right away
	if v.rows() != rows-1 {
		t.Fatal("the deletion was not saved at the end")
	}
}

// Results belong to the time from turning private RSS on to turning it off.
// That a file is missing or changed is true at any time.
func TestEarlierActivationKeepsOffNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, earlier := v.episode(), v.use()
	stored := earlier.stored[id]
	v.write(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, strings.Repeat("a", 32), v.id)
	other := stored
	other.hash = strings.Repeat("b", 64)
	earlier.take(id, other, v.watched("earlier"))
	current := v.use()
	if current.uses(id, other) {
		t.Fatal("a result of the earlier activation used")
	}
	v.stored()
	if v.row(id) != stored.hash {
		t.Fatal("the earlier activation changed a current result")
	}
	earlier.reject(id)
	if current.uses(id, stored) {
		t.Fatal("a file listed that was found to have changed")
	}
	v.stored()
	if v.row(id) != "" {
		t.Fatal("the rejection was not saved")
	}
	// What was not saved ends with private RSS and does not stay in memory.
	release := v.block()
	current.take(id, stored, v.watched("current"))
	release()
	v.g.action(t, v.page(), "disable", "", http.StatusSeeOther)
	v.stored()
	if v.rows() != 0 || !v.r.results.empty() || v.r.results.bytes != 0 {
		t.Fatal("something is left")
	}
}

// The catalogue can be busy for long. Whoever finds something out goes on, and
// the end has one limit for everything.
func TestNobodyWaitsForSavingNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	id, d, feed := v.episode(), v.g.delivery, v.use()
	stored, file := feed.stored[id], v.watched("file")
	d.startPreparing(nil)
	release := v.block()
	soon(t, "finding something out", time.Second, func() {
		feed.reject(id)
		feed.take(id, stored, file)
		v.r.results.keepPicture(v.r.catalogue, v.id, strings.Repeat("c", 64), pictureResult{{Bool: true, Valid: true}})
		d.prepareSoon()
	})
	asked, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	soon(t, "a wait that was given up", time.Second, func() {
		if v.r.results.finish(asked) {
			t.Error("saved although the catalogue is busy")
		}
	})
	// A request waits for the catalogue, and then gets everything or nothing.
	list := make(chan string)
	go func() { list <- v.list() }()
	time.Sleep(300 * time.Millisecond)
	release()
	if got := <-list; got != first && got != "later" {
		t.Fatal("part of a feed delivered")
	}
	v.stored()

	release = v.block()
	feed.reject(id)
	d.stopAndWait()
	soon(t, "the end", resultSaveLimit+time.Second, v.r.results.close)
	soon(t, "asking after the end", time.Second, func() { _ = v.r.results.finish(t.Context()) })
	release()
}

// PodCairn can stop at any moment of a preparation. What it found out is saved
// or found out again, and the next feed is the same.
func TestStopDuringPreparationNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	for n := range 6 {
		v.write(`DELETE FROM delivery_checks`)
		v.write(`DELETE FROM picture_checks`)
		v.restart(0)
		v.g.delivery.startPreparing(nil)
		time.Sleep(time.Duration(n*n) * 8 * time.Millisecond)
		soon(t, "stopping", resultSaveLimit, func() { v.restart(rssFeedLook) })
		if v.list() != first {
			t.Fatal("another feed")
		}
	}
}

// The number of deletions changes with every result that is gone, saved or not,
// but not with a file that has none.
func TestOnlyLostResultsAreCountedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.stored()
	id, feed, file, store := v.episode(), v.use(), v.watched("file"), &v.r.results
	number := func() uint64 { _, _, n := store.deletions(v.id); return n }
	before := number()
	store.drop(v.r.catalogue, v.id, id)
	v.stored()
	stored := number()
	if stored == before {
		t.Fatal("a stored result")
	}
	for range 3 {
		store.drop(v.r.catalogue, v.id, id)
		v.stored()
	}
	if number() != stored {
		t.Fatal("nothing was lost")
	}
	release := v.block()
	feed.take(id, syntheticResult("a"), file)
	store.drop(v.r.catalogue, v.id, id)
	release()
	v.stored()
	if number() == stored {
		t.Fatal("a result that was not saved yet")
	}
}

// Saving takes what is newest when it gets the catalogue, and what replaces an
// entry while it is being saved stays.
func TestSavingTakesTheNewestNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, feed, file, store := v.episode(), v.use(), v.watched("file"), &v.r.results
	release := v.block()
	feed.take(id, syntheticResult("a"), file)
	saved := make(chan bool)
	go func() { saved <- store.finish(t.Context()) }()
	time.Sleep(50 * time.Millisecond)
	feed.take(id, syntheticResult("b"), file)
	release()
	if !<-saved || v.row(id) != syntheticResult("b").hash {
		t.Fatal("an earlier result saved after a later one")
	}
	feed.take(id, syntheticResult("a"), file)
	files, pictures := store.batch()
	feed.take(id, syntheticResult("c"), file)
	store.saved(nil, files, pictures, nil)
	v.stored()
	if v.row(id) != syntheticResult("c").hash {
		t.Fatal("a later result lost")
	}
	// What belongs to a podcast that is gone does not keep others waiting.
	store.drop(v.r.catalogue, strings.Repeat("9", 32), id)
	store.keepFile(v.r.catalogue, strings.Repeat("9", 32), id, syntheticResult("a"))
	store.keepPicture(v.r.catalogue, strings.Repeat("9", 32), strings.Repeat("a", 64), pictureResult{{Valid: true}})
	feed.take(id, syntheticResult("d"), file)
	v.stored()
	if v.row(id) != syntheticResult("d").hash || !store.empty() {
		t.Fatal("not saved")
	}
}

// While nothing can be saved, results are left out above a limit. Rejections
// are kept, and a newer result still takes the place of an earlier one.
func TestUnsavedResultsKeepToTheLimitNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	feed, file, store := v.use(), v.watched("file"), &v.r.results
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	release := v.block()
	for n := range maxUnsavedResults + 100 {
		feed.take(name(n), syntheticResult("a"), file)
	}
	store.keepPicture(v.r.catalogue, v.id, strings.Repeat("c", 64), pictureResult{{Valid: true}})
	feed.take(name(0), syntheticResult("b"), file)
	for n := range 900 {
		v.g.delivery.reject(v.id, name(n+100))
	}
	if store.accepted != maxUnsavedResults-900 || len(store.pictures) != 0 || len(store.files) != maxUnsavedResults {
		t.Fatal(store.accepted, len(store.pictures), len(store.files))
	}
	// What was left out counts for the feed that found it out.
	feed.take(name(5000), syntheticResult("a"), file)
	if !feed.uses(name(5000), syntheticResult("a")) || !feed.uses(name(0), syntheticResult("b")) || feed.uses(name(150), syntheticResult("a")) {
		t.Fatal("wrong results used")
	}
	text := syntheticResult("a")
	text.private, text.compared = true, make([]byte, 1<<20)
	for n := range 40 {
		feed.take(name(6000+n), text, file)
	}
	if store.bytes > maxUnsavedBytes {
		t.Fatal("too many texts in memory", store.bytes)
	}
	release()
	v.stored()
	if store.accepted != 0 || store.bytes != 0 || v.row(name(0)) != syntheticResult("b").hash || v.row(name(150)) != "" {
		t.Fatal("not saved")
	}
}

// A file whose texts are too many to be stored is not read again for each
// feed, but is when something else is private.
func TestLargeTextsCountWhileRunningNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, rows := v.episode(), v.rows()
	large := v.use().stored[id]
	large.hash = strings.Repeat("e", 64)
	v.use().take(id, large, v.watched("large"))
	v.stored()
	if v.rows() != rows || v.row(id) == large.hash || !v.use().uses(id, large) {
		t.Fatal("the result was stored or lost")
	}
	v.write(`INSERT INTO private_locators(podcast_id,value,role) VALUES(?,'https://media.invalid/x?token=nowhere-0001','link')`, v.id)
	if v.use().uses(id, large) {
		t.Fatal("used without being compared again")
	}
	v.write(`DELETE FROM private_locators WHERE value LIKE '%nowhere-0001'`)
	if !v.use().uses(id, large) {
		t.Fatal("not used with the private values it was compared with")
	}
	v.g.delivery.reject(v.id, id)
	if v.use().uses(id, large) {
		t.Fatal("used after a rejection")
	}
}

// Two uses of a picture can be found out at the same time by work that does
// not know of each other, and be saved in any order.
func TestPictureResultsMerge(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	hash := strings.Repeat("a", 64)
	whole := pictureResult{{Bool: true, Valid: true}}
	servable := pictureResult{{}, {Bool: true, Valid: true}}
	stored := func() (v pictureResult) {
		t.Helper()
		if !r.results.finish(t.Context()) {
			t.Fatal("not stored")
		}
		catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT whole,servable FROM picture_checks WHERE sha256=?`, hash).Scan(&v[pictureWhole], &v[pictureServable])
		}))
		return v
	}
	clean := func() {
		catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM picture_checks`); return e }))
	}
	keep := func(v pictureResult) { r.results.keepPicture(r.catalogue, testPodcastID, hash, v) }
	for _, order := range [][2]pictureResult{{whole, servable}, {servable, whole}} {
		keep(order[0])
		keep(order[1])
		if stored() != whole.merge(servable) {
			t.Fatal("a result lost before saving")
		}
		clean()
		keep(order[0])
		_ = stored()
		keep(order[1])
		if stored() != whole.merge(servable) {
			t.Fatal("a stored result lost")
		}
		// One of an earlier revision says nothing about the current one.
		catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE picture_checks SET rules=rules+1`); return e }))
		keep(order[0])
		if stored() != order[0] {
			t.Fatal("results of two revisions mixed")
		}
		clean()
	}
}

// Whatever happens at the same time, and in whatever order: no feed lists a
// file that is known to have changed or that was rejected, or relies on texts
// that were not compared with what is private in it. No result from before
// private RSS was turned off is stored after that, no rejected one stays
// stored, and no part of a picture's result is lost.
func TestResultsInAnyOrderNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.write(`DELETE FROM delivery_checks`)
	d, store := v.g.delivery, &v.r.results
	seed := time.Now().UnixNano()
	t.Log("seed", seed)
	const versions, contexts = 4, 5
	dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "files")))
	catMust(t, e)
	defer dir.Close()
	word := func(file, version int) string { return fmt.Sprintf("word-%d-%d-synthetic", file, version) }
	body := func(file, version int) []byte { return []byte(strings.Repeat(word(file, version)+"\n", 20)) }
	metas := make([]PodcastMeta, contexts)
	private := func(file, version, context int) bool { return (file*7+version*3+context)%4 == 0 }
	type file struct {
		mu       sync.Mutex // the world changes it, or a feed decides
		id       string
		version  int
		changes  int
		looked   int // changes at the last finished look, or -1
		rejected bool
	}
	files := make([]*file, 6)
	for i := range files {
		files[i] = &file{id: fmt.Sprintf("%032x", i+1), looked: -1}
		catMust(t, os.WriteFile(filepath.Join(dir.Name(), files[i].id), body(i, 0), 0600))
	}
	for c := range metas {
		secrets := []string{"nowhere-0001"}
		for i := range files {
			for version := range versions {
				if private(i, version, c) {
					secrets = append(secrets, word(i, version))
				}
			}
		}
		metas[c] = PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets, metadataMatcher: newSecretMatcher(secrets)}
	}
	facts := strings.Repeat("0", 64)
	var values, activation, listed, saves atomic.Int64
	name := func(n int64) string { return fmt.Sprintf("%032x", n) }
	v.write(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, name(0), v.id)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	begin := time.Now()
	enough := func() bool { return listed.Load() >= 60 && saves.Load() >= 20 && time.Since(begin) > 4*time.Second }
	pause := func(r *rand.Rand) { time.Sleep(time.Duration(r.Intn(300)) * time.Microsecond) }
	var work sync.WaitGroup
	run := func(n int64, step func(r *rand.Rand)) {
		work.Go(func() {
			for r := rand.New(rand.NewSource(seed + n)); ctx.Err() == nil && !t.Failed() && !enough(); {
				step(r)
				pause(r)
			}
		})
	}
	feed := func(r *rand.Rand) {
		c := int(values.Load())
		_, checks := d.withFeedChecks(t.Context(), v.id, &metas[c], fmt.Sprint("context-", c), 0)
		if checks == nil {
			t.Error("no results")
			return
		}
		var began int64
		_, _ = fmt.Sscanf(checks.began.podcast, "%x", &began)
		for _, i := range r.Perm(len(files)) {
			pause(r)
			f := files[i]
			f.mu.Lock()
			version := f.version
			if r.Intn(4) == 0 {
				version = r.Intn(versions) // what the catalogue says is not what is there
			}
			hash := catalogueDigest(body(i, version))
			if r.Intn(2) == 0 {
				if checks.skip(f.id, hash, facts, false) {
					listed.Add(1)
					if f.rejected || f.looked >= 0 && f.looked != f.changes {
						t.Error("listed although it is known to have changed")
					}
					if private(i, version, c) {
						t.Error("listed although its texts are private")
					}
				}
				f.mu.Unlock()
				continue
			}
			change, e := d.watchName(dir, f.id)
			changes := f.changes
			f.mu.Unlock()
			if e != nil {
				continue
			}
			pause(r)
			b, e := os.ReadFile(filepath.Join(dir.Name(), f.id))
			catMust(t, e)
			pause(r)
			f.mu.Lock()
			if catalogueDigest(b) != hash {
				d.reject(v.id, f.id)
				f.rejected = true
			} else if !private(i, version, c) {
				compared := &comparedText{}
				compared.text(word(i, version))
				// The stamp tells what the result belongs to.
				result := fileResult{hash: hash, facts: facts, stamp: fmt.Sprintf("%d:1:1.1:1.1", began), private: true, compared: compared.pack("")}
				open := &intentFile{change: change}
				valid := d.currentChange(open)
				if checks.take(f.id, result, open); valid {
					f.rejected, f.looked = false, changes
				}
			}
			f.mu.Unlock()
		}
	}
	for n := range int64(4) {
		run(n, feed)
	}
	run(10, func(r *rand.Rand) { // files
		i := r.Intn(len(files))
		f := files[i]
		f.mu.Lock()
		defer f.mu.Unlock()
		f.version = r.Intn(versions)
		f.changes++
		if e := os.WriteFile(filepath.Join(dir.Name(), f.id), body(i, f.version), 0600); e != nil {
			t.Error(e)
		}
		time.Sleep(time.Millisecond)
	})
	run(11, func(r *rand.Rand) { // everything else that changes
		time.Sleep(10 * time.Millisecond)
		switch r.Intn(6) {
		case 0, 1:
			values.Store(int64(r.Intn(contexts)))
		case 2:
			catMust(t, v.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
				_, e := tx.Exec(`DELETE FROM delivery_checks`)
				if e == nil {
					_, e = tx.Exec(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, name(activation.Add(1)), v.id)
				}
				return e
			}))
		case 4: // there were too many rejections or private texts
			store.mu.Lock()
			store.forget(v.r.catalogue, v.id)
			store.mu.Unlock()
		case 5: // so many files were looked at that only one is remembered
			for _, f := range files {
				f.mu.Lock()
			}
			d.mu.Lock()
			for len(d.looks.entries) > 1 {
				d.forgetOldestLook()
			}
			for _, f := range files {
				if d.looks.entries[f.id] == nil {
					f.looked = -1
				}
				f.mu.Unlock()
			}
			d.mu.Unlock()
		case 3: // files are no longer watched
			for _, f := range files {
				f.mu.Lock()
			}
			d.mu.Lock()
			d.changes.reset()
			d.mu.Unlock()
			for _, f := range files {
				f.looked = -1
				f.mu.Unlock()
			}
		}
	})
	run(12, func(r *rand.Rand) { // saving, also without success
		if r.Intn(3) == 0 {
			limit, cancel := context.WithTimeout(t.Context(), time.Duration(r.Intn(2000))*time.Microsecond)
			defer cancel()
			_ = store.finish(limit)
		} else if store.finish(t.Context()) {
			saves.Add(1)
		}
		var act string
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			var wrong int
			if e := q.QueryRowContext(t.Context(), `SELECT activation_id FROM rss_podcasts WHERE podcast_id=?`, v.id).Scan(&act); e != nil {
				return e
			}
			var n int64
			_, _ = fmt.Sscanf(act, "%x", &n)
			e := q.QueryRowContext(t.Context(), `SELECT count(*) FROM delivery_checks WHERE podcast_id=? AND stamp NOT LIKE ?`, v.id, fmt.Sprint(n, ":%")).Scan(&wrong)
			if wrong != 0 {
				t.Error("a result from before private RSS was turned off is stored")
			}
			return e
		}))
	})
	var pictures sync.Map
	run(13, func(r *rand.Rand) {
		var result pictureResult
		use, hash := r.Intn(int(pictureUses)), fmt.Sprintf("%064x", r.Intn(200))
		result[use] = sql.NullBool{Bool: true, Valid: true}
		store.keepPicture(v.r.catalogue, v.id, hash, result)
		pictures.Store(fmt.Sprint(hash, use), true)
	})
	work.Wait()
	if t.Failed() {
		return
	}
	v.stored()
	for _, f := range files {
		if look, _ := d.looks.get(f.id); look.rejected && v.row(f.id) != "" {
			t.Error("a rejected result is still stored")
		}
	}
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		pictures.Range(func(key, _ any) bool {
			k := key.(string)
			var known bool
			if e := q.QueryRowContext(t.Context(), `SELECT coalesce(CASE ? WHEN '0' THEN whole ELSE servable END,0) FROM picture_checks WHERE podcast_id=? AND sha256=?`, k[64:], v.id, k[:64]).Scan(&known); e != nil || !known {
				t.Error("part of a picture's result lost", e)
				return false
			}
			return true
		})
		return nil
	}))
	t.Log(listed.Load(), "listed,", saves.Load(), "times saved")
	if !enough() {
		t.Fatal("too little happened")
	}
}

// The byte limit holds for the texts of results that take the place of others.
func TestReplacedResultsKeepToTheLimitNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	feed, file, store := v.use(), v.watched("file"), &v.r.results
	release := v.block()
	defer release()
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	text := syntheticResult("a")
	text.private = true
	for _, size := range []int{1, 1 << 20, 1 << 10, 1 << 20} {
		text.compared = make([]byte, size)
		for n := range 100 {
			feed.take(name(n), text, file)
		}
		held := 0
		for _, r := range store.files {
			held += len(r.compared)
		}
		if held != store.bytes || held > maxUnsavedBytes || len(store.files) != 100 {
			t.Fatal(held, "held,", store.bytes, "counted,", len(store.files), "files")
		}
	}
}

// Rejections that can't be saved don't fill the memory, however many there
// are, and none of them is forgotten: the results of the podcast go instead.
func TestManyRejectionsKeepToTheLimitNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, d, store := v.episode(), v.g.delivery, &v.r.results
	d.looks.limit = 2000
	good := v.use().stored[id]
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	catMust(t, v.r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		for n := range 5120 {
			if _, e := tx.Exec(`INSERT INTO delivery_checks SELECT podcast_id,?,sha256,rules,facts,stamp,compared FROM delivery_checks WHERE object_id=?`, name(n), id); e != nil {
				return e
			}
		}
		return nil
	}))
	before := v.use()
	if !before.uses(name(5000), good) || !before.uses(id, good) {
		t.Fatal("result not used")
	}
	release := sync.OnceFunc(v.block())
	defer release()
	for n := range 5120 {
		d.reject(v.id, name(n))
		if n := len(store.files) + len(store.forgotten); n > maxUnsavedDeletions+1 || len(d.looks.entries) > d.looks.limit {
			t.Fatal(n, "rejections are kept, and", len(d.looks.entries), "looks")
		}
	}
	result := syntheticResult("a")
	before.take(id, result, v.watched("again")) // found out after it was all given up
	release()
	after := v.use()
	for n := range 5120 {
		if before.uses(name(n), good) || after.uses(name(n), good) {
			t.Fatal("a rejected file is used", n)
		}
	}
	v.stored()
	if !before.uses(id, result) || !v.use().uses(id, result) || v.rows() != 1 {
		t.Fatal("wrong results left", v.rows())
	}
	if store.unsaved() != 0 || len(store.texts) != 1 {
		t.Fatal("something is still kept")
	}
}

// A rejection that is no longer remembered, because many files were looked at
// since, holds for a feed that read the result before.
func TestOldRejectionStillHoldsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, d := v.episode(), v.g.delivery
	good, before := v.use().stored[id], v.use()
	d.looks.limit = 100
	d.reject(v.id, id)
	v.stored() // the stored result is gone
	for n := range 200 {
		d.reject("another", fmt.Sprintf("%032x", n))
		v.stored()
	}
	if _, ok := d.looks.entries[id]; ok || len(d.looks.entries) > 100 {
		t.Fatal("every look is kept")
	}
	if before.uses(id, good) || v.use().uses(id, good) {
		t.Fatal("a rejected file is used again")
	}
	// The same for a file that was seen to change, though nobody rejected it.
	other := v.watched("other")
	before.take(id, good, other)
	v.stored()
	d.mu.Lock()
	other.change.changed = true
	d.changes.names.remove(other.change.name)
	d.mu.Unlock()
	for n := range 200 {
		d.reject("another", fmt.Sprintf("%032x", n+1000))
	}
	if before.uses(id, good) || v.use().uses(id, good) {
		t.Fatal("a changed file is used again")
	}
	v.stored()
	if v.row(id) != "" {
		t.Fatal("its result is still stored")
	}
}

// Until a deletion is saved, a feed that begins doesn't use the row.
func TestUnsavedDeletionHoldsForNewFeedsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, store := v.episode(), &v.r.results
	good := v.use().stored[id]
	pending := func(what string) {
		t.Helper()
		if v.use().uses(id, good) || v.row(id) == "" {
			t.Fatal(what)
		}
	}
	store.mu.Lock()
	store.stopped = true // nothing is saved for now
	store.mu.Unlock()
	store.drop(v.r.catalogue, v.id, id)
	pending("a result is used that is to be deleted")
	store.mu.Lock()
	store.forget(v.r.catalogue, v.id)
	store.mu.Unlock()
	pending("a result of a podcast is used whose results are all to be deleted")
	if !store.save(t.Context(), v.r.catalogue) || v.rows() != 0 {
		t.Fatal("not deleted", v.rows())
	}
}

// Results with texts that are private now are deleted, also one that is not
// saved yet.
// How many deletions wait is limited for all podcasts together. Above that, the
// podcast with the most is examined again.
func TestPrivateRowsAreDeletedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, store := v.episode(), &v.r.results
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	store.beginComparison(v.id, "context")
	newer := syntheticResult("b")
	newer.private, newer.context, newer.compared = true, "context", []byte{0}
	for range 2 {
		store.notPublic(v.r.catalogue, v.id, id)
		if files, all, _ := store.deletions(v.id); !slices.Contains(files, id) || all {
			t.Fatal("not deleted", files)
		}
		store.keepFile(v.r.catalogue, v.id, id, newer)
	}
	store.notPublic(v.r.catalogue, v.id, id)
	release := sync.OnceFunc(v.block())
	defer release()
	store.beginComparison("small", "context")
	store.notPublic(v.r.catalogue, "small", name(0))
	for n := range 3 * maxUnsavedDeletions {
		store.notPublic(v.r.catalogue, v.id, name(n))
		if n := len(store.files) - store.accepted; n > maxUnsavedDeletions {
			t.Fatal(n, "deletions are waiting")
		}
	}
	if files, all, _ := store.deletions("small"); len(files) != 1 || all || store.forgotten[v.id] == 0 {
		t.Fatal("the wrong podcast was given up")
	}
	store.endComparison(v.id, true)
	release()
	v.stored()
	if v.rows() != 0 || store.unsaved() != 0 {
		t.Fatal("results left", v.rows())
	}
}

// A stored result with something private never counts again, whatever becomes of
// a newer one: while that waits, when it is saved, or when it no longer counts
// itself and is left out.
func TestOlderRowNeverReturnsNative(t *testing.T) {
	for name, change := range map[string]func(*fileResult){
		"other bytes":        func(r *fileResult) { r.hash = strings.Repeat("b", 64) },
		"other facts":        func(r *fileResult) { r.facts = strings.Repeat("1", 64) },
		"earlier activation": func(r *fileResult) { r.facts, r.activation.podcast = strings.Repeat("1", 64), "earlier" },
	} {
		t.Run(name, func(t *testing.T) {
			v := newCheckedArchive(t)
			_ = v.list()
			id, d, store := v.episode(), v.g.delivery, &v.r.results
			before := v.use()
			old := before.stored[id]
			if !old.private || !before.uses(id, old) {
				t.Fatal("no stored result with texts")
			}
			store.mu.Lock()
			store.stopped = true // nothing is saved for now
			store.mu.Unlock()
			store.beginComparison(v.id, "context")
			newer := old
			change(&newer)
			newer.context, newer.compared = "context", []byte{0}
			store.notPublic(v.r.catalogue, v.id, id)
			store.keepFile(v.r.catalogue, v.id, id, newer)
			store.endComparison(v.id, true)
			load := func() *feedChecks {
				checks := &feedChecks{d: d, podcast: v.id, context: "context", stored: map[string]fileResult{}, own: map[string]fileResult{}, era: store.era(v.id)}
				catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error { return checks.load(t.Context(), q) }))
				return checks
			}
			counts := name != "earlier activation"
			after := load()
			if v.row(id) != old.hash || before.uses(id, old) || after.uses(id, old) || after.uses(id, newer) != counts {
				t.Fatal("the older result is used, or the newer one isn't")
			}
			if !store.save(t.Context(), v.r.catalogue) {
				t.Fatal("not saved")
			}
			for _, checks := range []*feedChecks{after, load()} {
				if checks.uses(id, newer) != counts || checks.uses(id, old) {
					t.Fatal("wrong result after saving")
				}
			}
			if (v.row(id) == "") == counts {
				t.Fatal("wrong row", v.row(id))
			}
		})
	}
}

// A feed that read a result before it was deleted for a new private value
// doesn't list the file any more, because it may change unnoticed from then on.
func TestDeletedRowEndsForEarlierFeedsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, d, store := v.episode(), v.g.delivery, &v.r.results
	before := v.use()
	old := before.stored[id]
	d.mu.Lock()
	for len(d.looks.entries) > 0 {
		d.forgetOldestLook()
	}
	d.mu.Unlock()
	if !before.uses(id, old) {
		t.Fatal("result not used")
	}
	store.beginComparison(v.id, "context")
	store.notPublic(v.r.catalogue, v.id, id)
	store.endComparison(v.id, true)
	v.stored()
	if before.uses(id, old) {
		t.Fatal("a deleted result is still used")
	}
	before.take(id, old, v.watched("again"))
	if !before.uses(id, old) {
		t.Fatal("what it found out itself is not used")
	}
}

// An extra that isn't as it should be is given up for every feed, also if
// whoever finds that has no result for it.
func TestDamagedExtraEndsForEveryFeedNative(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"second name":   func(path string) error { return os.Link(path, path+"-second") },
		"three names":   func(path string) error { return errors.Join(os.Link(path, path+"-b"), os.Link(path, path+"-c")) },
		"a link":        func(path string) error { return errors.Join(os.Rename(path, path+"-b"), os.Symlink(path+"-b", path)) },
		"open to all":   func(path string) error { return os.Chmod(path, 0666) },
		"missing":       os.Remove,
		"other size":    func(path string) error { return os.WriteFile(path, []byte("x"), 0600) },
		"unsafe folder": func(path string) error { return os.Chmod(filepath.Dir(path), 0755) },
		"no folder":     func(path string) error { return os.Rename(filepath.Dir(path), filepath.Dir(path)+"-away") },
	} {
		test := func(t *testing.T, picture bool) {
			v := newCheckedArchive(t)
			_ = v.list()
			var id string
			catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
				return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN companion_assets ON asset_id=object_id WHERE kind='transcript' LIMIT 1`).Scan(&id)
			}))
			before, d := v.use(), v.g.delivery
			old := before.stored[id]
			v.write(`DELETE FROM delivery_checks`)
			d.mu.Lock()
			for len(d.looks.entries) > 0 {
				d.forgetOldestLook()
			}
			d.mu.Unlock()
			if !before.uses(id, old) {
				t.Fatal("result not used")
			}
			path := filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
			info, e := os.Stat(path)
			catMust(t, e)
			catMust(t, damage(path))
			if picture { // the pictures of chapters are opened by themselves
				dir, e := d.extraFolder(t.Context(), v.id, id)
				if e == nil {
					defer dir.Close()
					_, e = d.openExtra(dir, v.id, id, old.hash, info.Size())
				}
				if !errors.Is(e, errAcquisitionHeld) {
					t.Fatal("not refused", e)
				}
			} else if _, e := d.openCompanionFilePresentation(t.Context(), v.r, v.id, id, nil); !errors.Is(e, errAcquisitionHeld) {
				t.Fatal("not refused", e)
			}
			if before.uses(id, old) {
				t.Fatal("an earlier feed still lists it")
			}
			if strings.HasSuffix(name, "folder") { // the pictures of chapters are opened by themselves
				if _, e := d.extraFolder(t.Context(), v.id, "picture"); !errors.Is(e, errAcquisitionHeld) {
					t.Fatal("not refused", e)
				}
				if look, _ := d.looks.get("picture"); !look.rejected {
					t.Fatal("a picture in it is still listed")
				}
				if allowed, e := d.otherRecordingAllowed(t.Context(), v.id, rssFile{id: "recording", name: "recording"}); allowed || e != nil {
					t.Fatal("not refused", e)
				}
				if look, _ := d.looks.get("recording"); !look.rejected {
					t.Fatal("a recording in it is still listed")
				}
			}
		}
		t.Run(name, func(t *testing.T) { test(t, false) })
		t.Run(name+", picture", func(t *testing.T) { test(t, true) })
	}
	// That a file can't be looked at says nothing about it.
	v := newCheckedArchive(t)
	_ = v.list()
	before := v.use()
	var id string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT object_id FROM delivery_checks JOIN companion_assets ON asset_id=object_id WHERE kind='transcript' LIMIT 1`).Scan(&id)
	}))
	old := before.stored[id]
	for _, path := range []string{filepath.Join(protectedFolder(v.id), companionFilename(id)), protectedFolder(v.id)} {
		path = filepath.Join(anchorDir(v.r.private), path)
		info, e := os.Stat(path)
		catMust(t, e)
		catMust(t, os.Chmod(path, 0))
		_, e = v.g.delivery.openCompanionFilePresentation(t.Context(), v.r, v.id, id, nil)
		catMust(t, os.Chmod(path, info.Mode().Perm()))
		if !errors.Is(e, errInspectionUncertain) {
			t.Fatal("not left out as uncertain:", path, e)
		}
	}
	v.stored()
	if look, _ := v.g.delivery.looks.get(id); look.rejected || v.row(id) != old.hash {
		t.Fatal("the result is gone")
	}
}

// If a result is deleted while a podcast is prepared, all files are looked at
// again before it counts as completely checked, but not without end.
func TestPreparationStartsAgainAfterDeletionNative(t *testing.T) {
	for _, always := range []bool{false, true} {
		t.Run(fmt.Sprint("always=", always), func(t *testing.T) {
			v := newCheckedArchive(t)
			_ = v.list()
			d, store, id := v.g.delivery, &v.r.results, v.episode()
			v.stored()
			d.preparation.mu.Lock()
			d.preparation.finished = map[string]unchecked{}
			d.preparation.mu.Unlock()
			again := 0
			d.preparePodcast(v.id, func() bool { // asked after each step but the last
				if again++; again == 1 || always { // it was looked at in the first step
					store.drop(v.r.catalogue, v.id, id)
				}
				return false
			})
			s, e := d.feedReadiness(t.Context(), v.id)
			catMust(t, e)
			// Without an end to it the podcast stays in line for a later pass.
			if again == 0 || again > 10 || s.looked == always || s.Ready() == always || !always && s.Checked != s.Episodes {
				t.Fatalf("%d more steps, %+v", again, s)
			}
		})
	}
}

// So does the result of an episode whose file is not as it has to be, but not
// of one that nobody could look at.
func TestUnsafeRecordingEndsForEveryFeedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, before, d := v.episode(), v.use(), v.g.delivery
	old := before.stored[id]
	item, e := d.episode(t.Context(), v.id, id)
	catMust(t, e)
	path := filepath.Join(v.media, item.folder, item.name)
	for _, c := range []struct {
		mode     os.FileMode
		rejected bool
	}{{0, false}, {0666, true}} {
		catMust(t, os.Chmod(path, c.mode))
		_, e = d.open(t.Context(), v.id, item)
		if e == nil {
			t.Fatal("opened")
		}
		d.rejectUnopened(verificationClassAudio, v.id, item, everyLook, e)
		look, _ := d.looks.get(id)
		if look.rejected != c.rejected || c.rejected && before.uses(id, old) {
			t.Fatal(c.mode, "wrong use of the result", e)
		}
	}
}

// A result from before private RSS was turned off and on again doesn't take
// away what was found out and saved since.
func TestLateResultLeavesCurrentRowNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.stored()
	id, store := v.episode(), &v.r.results
	current := v.use()
	late := current.stored[id]
	late.activation.podcast, late.compared = "earlier", []byte{0}
	store.keepFile(v.r.catalogue, v.id, id, late)
	v.stored()
	if v.row(id) != late.hash || !v.use().uses(id, current.stored[id]) || store.unsaved() != 0 {
		t.Fatal("the current result is gone")
	}
}

// If only the extras can't be looked at, a feed is complete apart from them, and
// has them again when that works.
func TestFeedWithoutUnreadableExtrasNative(t *testing.T) {
	v := newCheckedArchive(t)
	full := v.list()
	v.stored()
	rows := v.rows()
	files, e := filepath.Glob(filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), "companion-*"))
	if e != nil || len(files) == 0 {
		t.Fatal("no extras", e)
	}
	for _, path := range files {
		catMust(t, os.Chmod(path, 0))
	}
	v.g.delivery.feedLook = time.Hour // every file is looked at
	less := v.list()
	for _, path := range files {
		catMust(t, os.Chmod(path, privateFileMode))
	}
	if strings.Count(less, "<item>") != strings.Count(full, "<item>") || !strings.Contains(full, "<podcast:transcript") || strings.Contains(less, "<podcast:transcript") {
		t.Fatalf("wrong feed: %s", less)
	}
	v.stored()
	if v.rows() != rows {
		t.Fatal("results are gone", v.rows(), "of", rows)
	}
	if again := v.list(); !strings.Contains(again, "<podcast:transcript") {
		t.Fatal("the extras stay away")
	}
}

// unreadable makes reads of an open file fail, while its state stays known.
func unreadable(t *testing.T, f *os.File) {
	t.Helper()
	writer, e := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), os.O_WRONLY, 0)
	catMust(t, e)
	defer writer.Close()
	catMust(t, unix.Dup3(int(writer.Fd()), int(f.Fd()), unix.O_CLOEXEC))
}

// A read that fails after the digest was checked says nothing about an extra of
// any kind and size.
func TestFailedReadIsNoVerdictNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	var picture bytes.Buffer
	catMust(t, jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil))
	long := bytes.Repeat([]byte("Synthetic line\n"), int(maxCompanionBytes)/15+1)
	for _, c := range []struct {
		name, kind, typ, encoding string
		body                      []byte
	}{
		{"picture", artworkKind, "", "", picture.Bytes()},
		{"small text", transcriptKind, "text/plain", "utf-8", []byte("Synthetic")},
		{"text", transcriptKind, "text/plain", "utf-8", long},
		{"encoded text", transcriptKind, "text/plain", "iso-8859-1", long},
		{"subtitle", transcriptKind, "text/vtt", "utf-8", long},
		{"web page", transcriptKind, "text/html", "utf-8", long},
		{"timed text", transcriptKind, "application/json", "utf-8", long},
		{"chapters", chaptersKind, "", "utf-8", long},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "files")))
			catMust(t, e)
			defer dir.Close()
			id, hash := "synthetic", catalogueDigest(c.body)
			catMust(t, os.WriteFile(filepath.Join(dir.Name(), companionFilename(id)), c.body, 0600))
			f, e := d.openExtra(dir, v.id, id, hash, int64(len(c.body)))
			catMust(t, e)
			defer f.close()
			p := companionFilePresentation{f: f, hash: hash, kind: c.kind, meta: meta, encoding: c.encoding, representation: c.typ, typ: c.typ, podcast: v.id, id: id}
			catMust(t, unix.Fstat(int(f.file.Fd()), &p.stat))
			catMust(t, d.verify(t.Context(), f, hash))
			unreadable(t, f.file)
			ctx := v.r.withPictureResults(t.Context(), v.id)
			if _, _, e = d.qualifyCompanionFile(ctx, p, io.Discard, ""); !errors.Is(e, errInspectionUncertain) {
				t.Fatal("a verdict without reading:", e)
			}
			if found, _ := pictureResultsOf(ctx).find(hash); found[pictureServable].Valid {
				t.Fatal("remembered as a result of the picture")
			}
			if e = d.verify(t.Context(), f, strings.Repeat("0", 64)); !errors.Is(e, errInspectionUncertain) {
				t.Fatal("a digest without reading:", e)
			}
		})
	}
}

// Nor does it say anything about a recording.
func TestFailedReadOfRecordingNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.stored()
	id := v.episode()
	v.restart(time.Hour)
	d := v.g.delivery
	item, e := d.episode(t.Context(), v.id, id)
	catMust(t, e)
	for _, fails := range []bool{true, false} {
		f, e := d.open(t.Context(), v.id, item)
		catMust(t, e)
		catMust(t, d.verify(t.Context(), f, item.hash))
		if fails {
			unreadable(t, f.file)
		}
		allowed, e := d.archiveProof(t.Context(), f, item)
		f.close()
		if allowed == fails || errors.Is(e, errInspectionUncertain) != fails {
			t.Fatal(fails, allowed, e)
		}
	}
}

// An extra whose file can't be read for a moment is missing from the feed only
// in that moment.
func TestExtraReturnsAfterFailedReadNative(t *testing.T) {
	v := newCheckedArchive(t)
	full := v.list()
	v.restart(time.Hour)
	v.write(`DELETE FROM delivery_checks`)
	failed := 0
	probe := func(what string) {
		if what != "extra" {
			return
		}
		open, _ := os.ReadDir("/proc/self/fd")
		for _, x := range open {
			if name, _ := os.Readlink("/proc/self/fd/" + x.Name()); strings.HasPrefix(filepath.Base(name), "companion-") {
				fd, _ := strconv.Atoi(x.Name())
				// Unlike in unreadable, no change of the file is reported.
				handle, e := unix.Open(name, unix.O_PATH|unix.O_CLOEXEC, 0)
				if e == nil && unix.Dup3(handle, fd, unix.O_CLOEXEC) == nil {
					failed++
				}
				_ = unix.Close(handle)
			}
		}
	}
	faultProbe.Store(&probe)
	t.Cleanup(func() { faultProbe.Store(nil) })
	less := v.list()
	faultProbe.Store(nil)
	if failed == 0 || strings.Count(less, "<item>") != strings.Count(full, "<item>") || strings.Contains(less, "<podcast:transcript") {
		t.Fatalf("%d failed reads, wrong feed: %s", failed, less)
	}
	if again := v.list(); again != full {
		t.Fatalf("the extras stay away: %s", again)
	}
}

// Until results are deleted, the page doesn't count them as checked.
func TestReadinessLeavesOutDeletionsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d, store := v.g.delivery, &v.r.results
	checked := func() (n int) {
		t.Helper()
		s, e := d.feedReadiness(t.Context(), v.id)
		catMust(t, e)
		if s.Checked == 0 && s.CheckedExtras != 0 {
			t.Fatal("extras still counted")
		}
		return s.Checked
	}
	v.stored()
	all := checked()
	store.mu.Lock()
	store.stopped = true // nothing is saved for now
	store.mu.Unlock()
	s, e := d.feedReadiness(t.Context(), v.id)
	catMust(t, e)
	left, episode := s.open, v.episode()
	left.files = map[uint64]bool{}
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT episode_id,final_sha256 FROM episodes WHERE episode_id=?1 UNION ALL SELECT asset_id,sha256 FROM companion_assets`, episode)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, hash string
			if e = rows.Scan(&id, &hash); e != nil {
				return e
			}
			left.files[fileKey(id, hash)] = true
		}
		return rows.Err()
	}))
	d.preparation.mu.Lock() // a pass ended with one unchecked episode
	d.preparation.finished = map[string]unchecked{v.id: left}
	d.preparation.mu.Unlock()
	if s, e = d.feedReadiness(t.Context(), v.id); e != nil || !s.looked || !s.Ready() {
		t.Fatal("not ready", e)
	}
	store.drop(v.r.catalogue, v.id, v.episode())
	if n := checked(); all == 0 || n != all-1 {
		t.Fatal(n, "of", all, "checked")
	}
	if s, e = d.feedReadiness(t.Context(), v.id); e != nil || s.looked || s.Ready() {
		t.Fatal("still ready although a file is to be examined again", e)
	}
	store.mu.Lock()
	store.forget(v.r.catalogue, v.id)
	store.mu.Unlock()
	if n := checked(); n != 0 || v.rows() == 0 {
		t.Fatal(n, "still counted")
	}
}

// Podcasts whose results are all to go are worked off in steps, each with a
// limited number of rows. Nothing newer is saved for one before it is done.
func TestForgottenPodcastsAreDeletedInSteps(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	ctx, store := t.Context(), &r.results
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	good := syntheticResult("a")
	const rows = 2*forgottenRows + 100
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT OR REPLACE INTO rss_global(singleton,activation_id) VALUES(1,'` + name(1) + `')`,
			`INSERT OR REPLACE INTO rss_podcasts(podcast_id,activation_id) SELECT podcast_id,'` + name(1) + `' FROM podcasts`,
		} {
			if _, e := tx.Exec(q); e != nil {
				return e
			}
		}
		for n := range rows {
			if _, e := tx.Exec(`INSERT INTO delivery_checks(podcast_id,object_id,sha256,rules,facts,stamp) VALUES(?,?,?,?,?,?)`, testPodcastID, name(n), good.hash, deliveryRules, good.facts, good.stamp); e != nil {
				return e
			}
		}
		return nil
	}))
	count := func() (n int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM delivery_checks`).Scan(&n)
		}))
		return n
	}
	store.mu.Lock()
	store.stopped = true // the test saves
	store.forget(r.catalogue, testPodcastID)
	for n := range 8 * forgottenPodcasts {
		store.forget(r.catalogue, fmt.Sprint("another", n))
	}
	store.mu.Unlock()
	newer := syntheticResult("b")
	newer.activation = rssActivation{global: name(1), podcast: name(1)}
	store.keepFile(r.catalogue, testPodcastID, name(5), newer)
	if files, _ := store.batch(); len(files) != 0 {
		t.Fatal("a newer result would be saved before the deletion")
	}
	picture := strings.Repeat("c", 64) // that of a podcast doesn't wait
	store.keepPicture(r.catalogue, testPodcastID, picture, pictureResult{{Bool: true, Valid: true}})
	for steps, before, pending := 0, rows, len(store.forgotten); !store.empty(); steps++ {
		waits := store.forgotten[testPodcastID] != 0
		_, e := store.saveSome(ctx, r.catalogue)
		catMust(t, e)
		left := count()
		if before-left > forgottenRows || pending-len(store.forgotten) > forgottenPodcasts || steps > 20 {
			t.Fatal(before-left, "rows and", pending-len(store.forgotten), "podcasts in step", steps)
		}
		if held := len(store.files) == 1; held != waits {
			t.Fatal("the newer result was saved at the wrong time", left)
		}
		if store.pictures != nil {
			t.Fatal("another result had to wait")
		}
		before, pending = left, len(store.forgotten)
	}
	if count() != 1 || store.files != nil || store.forgotten != nil {
		t.Fatal("wrong rows left", count())
	}
}

// What was given up, saved or compared leaves no memory behind, and a deleted
// podcast nothing at all.
func TestReleasedResultsLeaveNoMemory(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	store := &r.results
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	store.stopped = true
	for p := range 40 {
		podcast := fmt.Sprint("podcast", p)
		store.beginComparison(podcast, "context")
		for n := range maxUnsavedDeletions / 4 {
			store.notPublic(r.catalogue, podcast, name(n))
		}
		store.endComparison(podcast, true)
		if len(store.files) > maxUnsavedDeletions {
			t.Fatal("too much is kept")
		}
	}
	store.beginComparison("one", "context")
	store.keepFile(r.catalogue, "one", name(3), syntheticResult("a"))
	store.drop(r.catalogue, "one", name(4))
	store.keepPicture(r.catalogue, "one", strings.Repeat("c", 64), pictureResult{{Valid: true}})
	store.mu.Lock()
	store.forget(r.catalogue, "one")
	store.mu.Unlock()
	for podcast := range store.texts {
		store.retire(podcast)
	}
	if len(store.texts) != 0 || store.unsaved() != 0 || store.accepted != 0 || store.bytes != 0 {
		t.Fatal("something is kept of a deleted podcast")
	}
}

// Nothing that comes after the deletion of a podcast brings its record back.
func TestLateNewsOfDeletedPodcastNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d, store, late := v.g.delivery, &v.r.results, v.use()
	id := v.episode()
	d.reject(v.id, id)
	v.stored()
	v.r.forgetPodcast(v.id)
	d.mu.Lock()
	for d.looks.order.Len() > 0 {
		d.forgetOldestLook()
	}
	d.mu.Unlock()
	store.endComparison(v.id, true)
	store.notPublic(v.r.catalogue, v.id, id)
	store.drop(v.r.catalogue, v.id, id)
	store.mu.Lock()
	store.forget(v.r.catalogue, v.id)
	store.mu.Unlock()
	result := syntheticResult("a")
	result.private, result.compared = true, []byte{0}
	late.take(id, result, v.watched("late"))
	_ = late.uses(id, result)
	store.current(v.id, "context", map[string]fileResult{id: result})
	v.stored()
	if len(store.texts) != 0 || store.unsaved() != 0 {
		t.Fatal("a deleted podcast has a record again")
	}
}

// The deletion of a podcast itself takes its records along.
func TestDeletedPodcastLeavesNoRecordNative(t *testing.T) {
	a := newGrowingArchive(t, 1)
	a.fetch(t)
	a.r.results.beginComparison(a.id, "context")
	a.r.results.endComparison(a.id, true)
	a.r.heldRetried.Store(a.id, uint32(1))
	catMust(t, a.remove(t))
	if len(a.r.results.texts) != 0 {
		t.Fatal("a record of a deleted podcast is kept")
	}
	for i, m := range []*sync.Map{&a.r.conflictsRead, &a.r.olderPagesRead, &a.r.heldRetried, &a.r.catalogue.recordedFeeds, &a.r.catalogue.fullReads, &a.r.catalogue.factsRead} {
		m.Range(func(key, _ any) bool { t.Error("map", i, "keeps", key); return true })
	}
}

// Which feeds were prepared is noted only for podcasts with private RSS.
func TestPreparationForgetsPodcastsWithoutRSSNative(t *testing.T) {
	v := newCheckedArchive(t)
	p := &v.g.delivery.preparation
	p.mu.Lock()
	p.finished = map[string]unchecked{v.id: {}, strings.Repeat("0", 32): {}, strings.Repeat("f", 32): {}}
	p.mu.Unlock()
	v.g.delivery.prepareAll()
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.finished[v.id]; !ok || len(p.finished) != 1 {
		t.Fatal("wrong podcasts noted", p.finished)
	}
}

// everyLook is for a finding that is newer than everything known about a file.
var everyLook = foundAt{math.MaxUint64, true}

func (d *rssDelivery) reject(podcast, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rejectLooks(podcast, id, everyLook)
}

func (v *feedChecks) reject(id string) { v.d.reject(v.podcast, id) }

// A result that is being saved while everything of its podcast is to be deleted
// is saved again after that.
func TestResultOutlastsDeletionOfAllNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	var id string
	var r fileResult
	use := v.use()
	for id, r = range use.stored {
		if !r.private {
			break
		}
	}
	if r.private || r.hash == "" {
		t.Fatal("no picture stored")
	}
	s, c := &v.r.results, v.r.catalogue
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error { // keeps the writer of the store waiting
		s.keepFile(c, v.id, id, r)
		files, pictures := s.batch()
		if files[resultKey{v.id, id}] == nil {
			t.Error("not to be saved")
		}
		s.mu.Lock()
		s.forget(c, v.id)
		s.mu.Unlock()
		_, e := saveResults(t.Context(), tx, files, pictures, s.comparedWith)
		s.saved(nil, files, pictures, nil)
		return e
	}))
	v.stored()
	if n := v.rows(); n != 1 {
		t.Fatal("stored after everything was deleted:", n)
	}
}

// Rows that are out of date by the catalogue itself are deleted by themselves,
// however many there are. Until then no feed uses them.
func TestOutdatedRowsLeaveTheOthers(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	ctx, store := t.Context(), &r.results
	good, activation := syntheticResult("a"), strings.Repeat("1", 32)
	const rows, unread, gone = 11000, 4700, 4400 // each more than one step, and than what may wait
	id := func(n int) string { return fmt.Sprintf("%064x", n) }
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT OR REPLACE INTO rss_global(singleton,activation_id) VALUES(1,'` + activation + `')`,
			`INSERT OR REPLACE INTO rss_podcasts(podcast_id,activation_id) SELECT podcast_id,'` + activation + `' FROM podcasts`,
		} {
			if _, e := tx.Exec(q); e != nil {
				return e
			}
		}
		for n := range rows {
			if n < rows-gone {
				if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,?,'transcript',?,'text/plain','',0,0,'retained','file',?)`, id(n), testPodcastID, testEpisodeID, fmt.Sprint("https://example.invalid/", n), good.hash); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,1)`, id(n)); e != nil {
					return e
				}
			}
			if n < unread {
				if _, e := tx.Exec(`INSERT INTO companion_file_observations(asset_id,status,checked_at) VALUES(?,'unreadable',1)`, id(n)); e != nil {
					return e
				}
			}
			if _, e := tx.Exec(`INSERT INTO delivery_checks(podcast_id,object_id,sha256,rules,facts,stamp) VALUES(?,?,?,?,?,?)`, testPodcastID, id(n), good.hash, deliveryRules, good.facts, good.stamp); e != nil {
				return e
			}
		}
		return nil
	}))
	store.mu.Lock()
	store.stopped = true // the test saves
	store.mu.Unlock()
	d := &rssDelivery{roots: r}
	loaded := func() int {
		t.Helper()
		v := &feedChecks{d: d, podcast: testPodcastID, stored: map[string]fileResult{}}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return v.load(ctx, q) }))
		return len(v.stored)
	}
	catMust(t, store.endUnread(ctx, r.catalogue))
	if n := loaded(); n != rows-unread {
		t.Fatal("before the deletion a feed uses", n)
	}
	store.dropGone(ctx, r.catalogue, testPodcastID)
	newer := good
	newer.activation = rssActivation{global: activation, podcast: activation}
	store.keepFile(r.catalogue, testPodcastID, id(0), newer) // was read again since
	for steps := 0; !store.empty(); steps++ {
		_, e := store.saveSome(ctx, r.catalogue)
		if catMust(t, e); steps > 20 {
			t.Fatal("no end")
		}
	}
	if n := loaded(); n != rows-unread-gone+1 || store.goneRows != nil {
		t.Fatal("left", n)
	}
	// Without such rows there is nothing to save.
	store.dropGone(ctx, r.catalogue, testPodcastID)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM companion_file_observations`); return e }))
	catMust(t, store.endUnread(ctx, r.catalogue))
	if !store.empty() {
		t.Fatal("something is to be saved")
	}
}

// Neither a request that waits for the results nor one that was already on its
// way shortens the pause after a failed save.
func TestFailedSaveKeepsItsPause(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	log := captureFaultLog(t)
	r.catalogue.readOnly = true // so that saving fails
	r.results.keepFile(r.catalogue, testPodcastID, "a", syntheticResult("a"))
	for range 5 {
		if r.results.finish(t.Context()) {
			t.Fatal("saved")
		}
		r.results.mu.Lock()
		r.results.wakeUp()
		r.results.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if n := strings.Count(log.String(), "results of file checks not stored"); n != 1 {
		t.Fatal(n, "attempts")
	}
}

// After a failed attempt many further results wait like few.
func TestFailedSaveWaitsWithManyResults(t *testing.T) {
	s := &resultStore{running: make(chan struct{}), wake: make(chan struct{}, 1)}
	for _, failing := range []bool{true, false} {
		s.failing = failing
		for n := range 2 * resultSaveCount {
			s.keepFile(nil, testPodcastID, fmt.Sprint(n), syntheticResult("a"))
		}
		if woken := len(s.wake) == 1; woken == failing {
			t.Error("failing", failing, "woken", woken)
		}
	}
}

// Work from before private RSS was turned off and on again ends late.
func TestLateResultLeavesNewerWaiting(t *testing.T) {
	s := &resultStore{stopped: true}
	at := func(order uint64, activation, digit string) fileResult {
		r := syntheticResult(digit)
		r.order, r.activation = order, rssActivation{podcast: activation}
		return r
	}
	for _, c := range []struct {
		r    fileResult
		want string
	}{{at(2, "new", "b"), "b"}, {at(1, "old", "a"), "b"}, {at(1, "new", "c"), "c"}, {at(3, "newest", "d"), "d"}} {
		s.keepFile(nil, testPodcastID, "file", c.r)
		if got := s.file(testPodcastID, "file"); got.hash[:1] != c.want {
			t.Error("kept", got.hash[:1], "not", c.want)
		}
	}
}

// A recording that can't be looked at doesn't keep the others from being
// prepared, and the podcast doesn't count as completely looked at.
func TestPreparationPassesOverOneRecordingNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	d.preparation.mu.Lock()
	d.preparation.finished = map[string]unchecked{}
	d.preparation.mu.Unlock()
	var folder, name string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT p.folder_name,n.exact_name FROM episodes e JOIN podcasts p USING(podcast_id) JOIN path_claims n USING(podcast_id,episode_id) WHERE p.podcast_id=? AND n.reason='owned' ORDER BY e.ordinal LIMIT 1`, v.id).Scan(&folder, &name)
	}))
	path := filepath.Join(v.media, folder, name)
	catMust(t, os.Chmod(path, 0))
	d.preparePodcast(v.id, nil)
	s, e := d.feedReadiness(t.Context(), v.id)
	catMust(t, e)
	if s.Episodes < 2 || s.Checked != s.Episodes-1 || s.CheckedExtras == 0 || s.looked {
		t.Fatalf("%+v", s)
	}
	catMust(t, os.Chmod(path, 0o640))
	d.preparePodcast(v.id, nil)
	if s, e = d.feedReadiness(t.Context(), v.id); e != nil || !s.Ready() || s.Checked != s.Episodes {
		t.Fatalf("%+v %v", s, e)
	}
}

// A check that ends without a result is no reason to call a feed ready, neither
// for a recording nor for an extra. The next attempt looks at it again.
func TestPreparationIsUnfinishedAfterFaultNative(t *testing.T) {
	defer faultProbe.Store(nil)
	for _, what := range []string{"recording", "extra"} {
		t.Run(what, func(t *testing.T) {
			v := newCheckedArchive(t)
			d := v.g.delivery
			d.preparation.mu.Lock()
			d.preparation.finished = map[string]unchecked{}
			d.preparation.mu.Unlock()
			var hit atomic.Bool
			probe := func(at string) {
				if at == what && !hit.Swap(true) {
					panic("synthetic")
				}
			}
			faultProbe.Store(&probe)
			d.preparePodcast(v.id, nil)
			faultProbe.Store(nil)
			s, e := d.feedReadiness(t.Context(), v.id)
			if e != nil || !hit.Load() || s.looked || what == "recording" && (s.Ready() || s.Checked != s.Episodes-1) {
				t.Fatalf("hit %v, %+v %v", hit.Load(), s, e)
			}
			d.preparePodcast(v.id, nil)
			if s, e = d.feedReadiness(t.Context(), v.id); e != nil || !s.looked || !s.Ready() {
				t.Fatalf("%+v %v", s, e)
			}
		})
	}
}

// So does an extra that can't be read. As long as nothing else is new, it is
// tried again less and less often.
func TestPreparationRestsAfterUnreadExtraNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	d := v.g.delivery
	d.preparation.mu.Lock()
	d.preparation.finished, d.preparation.unfinished, d.preparation.wake = map[string]unchecked{}, map[string]unchecked{}, make(chan struct{}, 1)
	d.preparation.started = true
	d.preparation.mu.Unlock()
	file := newKindFile(v, transcriptKind)
	for _, id := range feedAssets(t, v, transcriptKind) {
		if strings.Contains(first, id) {
			file.path = filepath.Join(file.folder, companionFilename(id))
		}
	}
	catMust(t, os.Chmod(file.path, 0))
	queued := func() bool {
		_, _ = d.preparation.next() // the one before has ended
		d.prepareAll()
		podcast, _ := d.preparation.next()
		return podcast == v.id
	}
	if !queued() {
		t.Fatal("not prepared at all")
	}
	d.preparePodcast(v.id, nil)
	s, e := d.feedReadiness(t.Context(), v.id)
	if e != nil || s.looked || s.Checked != s.Episodes {
		t.Fatalf("%+v %v", s, e)
	}
	if queued() {
		t.Fatal("no pause")
	}
	d.preparation.mu.Lock()
	d.preparation.unfinished[v.id] = unchecked{state: 9} // something is new
	d.preparation.mu.Unlock()
	if !queued() {
		t.Fatal("something new waits")
	}
	catMust(t, os.Chmod(file.path, 0o600))
	d.preparePodcast(v.id, nil)
	if s, e = d.feedReadiness(t.Context(), v.id); e != nil || !s.looked || !s.Ready() || len(d.preparation.unfinished) != 0 {
		t.Fatalf("%+v %v", s, e)
	}
}

// The numbers can be the same although one file has taken the place of another.
func TestPreparationComparesFilesNotNumbersNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	d.preparation.mu.Lock()
	d.preparation.finished, d.preparation.unfinished = map[string]unchecked{}, map[string]unchecked{}
	d.preparation.mu.Unlock()
	look := func() feedReadiness {
		t.Helper()
		s, e := d.feedReadiness(t.Context(), v.id)
		catMust(t, e)
		return s
	}
	_ = v.list()
	v.stored()
	asset := feedAssets(t, v, transcriptKind)[0]
	v.write(`DELETE FROM delivery_checks WHERE object_id='` + asset + `'`)
	before := look()
	if again := look(); again.files != before.files || again.open.state != before.open.state {
		t.Fatal("something new although nothing changed")
	}
	d.preparation.rest(v.id, before, true)
	if len(before.open.files) == 0 || d.preparation.unfinished[v.id].files != nil {
		t.Error("the files are kept although only their state is compared")
	}
	if s := look(); s.Ready() || !d.preparation.rests(v.id, s) {
		t.Fatalf("no pause: %+v", s)
	}
	d.finishPreparation(v.id, before, before)
	if s := look(); !s.looked || !s.Ready() || s.missed {
		t.Fatalf("not finished: %+v", s)
	}
	// The same file with other content.
	v.write(`UPDATE companion_assets SET sha256='` + strings.Repeat("ab", 32) + `' WHERE asset_id='` + asset + `'`)
	after := look()
	if after.Extras != before.Extras || after.CheckedExtras != before.CheckedExtras {
		t.Fatal("the numbers changed")
	}
	if after.Ready() {
		t.Error("ready although the new file was never looked at")
	}
	d.preparation.rest(v.id, before, true)
	if d.preparation.rests(v.id, look()) {
		t.Error("the new file waits for the pause of the old one")
	}
	d.finishPreparation(v.id, before, look())
	if s := look(); s.looked || s.missed {
		t.Errorf("not a pass without a gap that began before the new file came: %+v", s)
	}
	// Files that are not counted are new, too.
	d.preparation.mu.Lock()
	d.preparation.started, d.preparation.wake = true, make(chan struct{}, 1)
	d.preparation.mu.Unlock()
	queued := func() bool {
		_, _ = d.preparation.next()
		d.prepareAll()
		podcast, _ := d.preparation.next()
		_, _ = d.preparation.next()
		return podcast == v.id
	}
	v.write(`INSERT INTO companion_file_observations(asset_id,status,checked_at) VALUES('` + asset + `','missing',1)`)
	after = look()
	d.finishPreparation(v.id, after, after)
	if queued() {
		t.Error("prepared again although nothing changed")
	}
	v.write(`UPDATE companion_assets SET sha256='` + strings.Repeat("cd", 32) + `' WHERE asset_id='` + asset + `'`)
	if s := look(); s.Extras != after.Extras || s.looked || !s.Rechecking() {
		t.Errorf("the page doesn't say that a new file is still to be looked at: %+v", s)
	}
	if !queued() {
		t.Error("a file that isn't counted is not prepared")
	}
}

// A podcast that is in use at the end of a pass doesn't hide what it met before.
func TestBusyEndKeepsWhatWasMissedNative(t *testing.T) {
	preparationRetry = 10 * time.Millisecond
	defer func() { preparationRetry = time.Second }()
	for _, what := range []string{"extra", "step"} {
		v := newCheckedArchive(t)
		first := v.list()
		v.stored()
		path := ""
		file := newKindFile(v, transcriptKind)
		for _, id := range feedAssets(t, v, transcriptKind) {
			if strings.Contains(first, id) {
				path = filepath.Join(file.folder, companionFilename(id))
			}
		}
		v.restart(time.Hour)
		d := v.g.delivery
		d.preparation.mu.Lock()
		d.preparation.finished = map[string]unchecked{}
		d.preparation.mu.Unlock()
		if what == "extra" {
			catMust(t, os.Chmod(path, 0))
		}
		steps := 0
		probe := func(at string) {
			if at != "feed preparation" {
				return
			}
			if steps++; steps == 2 {
				v.write(`UPDATE podcasts SET held_reason='ancillary-fetch'`)
			} else if steps == 1 && what == "step" {
				panic("synthetic")
			}
		}
		faultProbe.Store(&probe)
		d.preparePodcast(v.id, nil)
		faultProbe.Store(nil)
		v.write(`UPDATE podcasts SET held_reason=NULL`)
		if s, e := d.feedReadiness(t.Context(), v.id); e != nil || steps < 2 || s.Ready() || !s.missed {
			t.Errorf("%q after %d steps: %+v %v", what, steps, s, e)
		}
	}
}

// A fault that concerns the whole podcast leaves it unfinished too, but it is
// tried again as soon as before. A busy podcast says nothing about its files.
func TestUnpreparedPodcastNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.stored()
	d := v.g.delivery
	d.preparation.mu.Lock()
	d.preparation.finished = map[string]unchecked{}
	d.preparation.mu.Unlock()
	d.preparePodcast(v.id, nil)
	for _, c := range []struct {
		cause         error
		ready, pauses bool
	}{{errWriterBusy, true, false}, {errUnsafePath, false, false}, {nil, false, true}} {
		d.unprepared(v.id, c.cause, c.cause == nil)
		s, e := d.feedReadiness(t.Context(), v.id)
		if e != nil || s.Ready() != c.ready || s.Missed() == c.ready || d.preparation.rests(v.id, s) != c.pauses {
			t.Errorf("%v: %+v %v", c.cause, s, e)
		}
	}
	d.preparePodcast(v.id, nil)
	if s, e := d.feedReadiness(t.Context(), v.id); e != nil || !s.Ready() || s.Missed() || !s.looked {
		t.Fatalf("%+v %v", s, e)
	}
}

// This holds for every kind of extra, wherever a feed uses it.
func TestPreparationNotesEveryUnreadExtraNative(t *testing.T) {
	v := newCheckedArchive(t)
	files := map[string]string{}
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT DISTINCT a.kind,a.asset_id FROM companion_assets a JOIN companion_declarations d ON d.current_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained' AND a.storage_kind='file'`, v.id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var kind, id string
			if e = rows.Scan(&kind, &id); e != nil {
				return e
			}
			files[kind] = filepath.Join(anchorDir(v.r.private), protectedFolder(v.id), companionFilename(id))
		}
		return rows.Err()
	}))
	for _, kind := range []string{artworkKind, chaptersKind, chapterArtKind, transcriptKind} {
		path, e := filepath.EvalSymlinks(files[kind])
		if e != nil {
			t.Fatal(kind, e)
		}
		v.restart(time.Hour)
		v.write(`DELETE FROM delivery_checks`)
		d := v.g.delivery
		for _, lost := range []bool{true, false} {
			mode := os.FileMode(0o600)
			if lost {
				mode = 0
			}
			catMust(t, os.Chmod(path, mode))
			d.preparation.mu.Lock()
			d.preparation.finished = map[string]unchecked{}
			d.preparation.mu.Unlock()
			for pass := range 2 { // the first one stores what it can
				d.preparePodcast(v.id, nil)
				if s, e := d.feedReadiness(t.Context(), v.id); e != nil || s.looked == lost || s.Ready() == lost {
					t.Errorf("%s lost %v pass %d: %+v %v", kind, lost, pass, s, e)
				}
			}
		}
	}
}

// A file that is missing for good loses no result when it is looked at again, so
// it doesn't keep its podcast in line, also if there are more files than looks.
func TestMissingFileEndsPreparationNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	v.stored()
	catMust(t, os.Remove(newKindFile(v, "recording").path))
	v.restart(time.Hour)
	d := v.g.delivery
	d.hint = nil
	d.mu.Lock()
	d.looks.limit = 3
	d.mu.Unlock()
	d.preparation.mu.Lock()
	d.preparation.finished = map[string]unchecked{}
	d.preparation.mu.Unlock()
	d.preparePodcast(v.id, nil)
	if s, e := d.feedReadiness(t.Context(), v.id); e != nil || !s.looked || !s.Ready() {
		t.Fatal("still in line", e)
	}
}
