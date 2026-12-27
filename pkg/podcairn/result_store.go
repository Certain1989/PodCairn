package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// The results of file and picture checks are saved a little later, all by the
// same goroutine. Nobody who finds something out waits for that, except for
// the preparation of feeds.
const (
	resultSaveCount = 256
	resultSaveBytes = 8 << 20
	resultSaveDelay = 2 * time.Second
	resultSaveLimit = 5 * time.Second // for one attempt, and for the last one
	resultSaveBatch = 1024            // rows in one transaction
	resultSaveRetry = time.Minute     // at most this long until the next attempt

	// With more than this waiting, further results are not kept. The file or
	// picture is then examined again another time. Rejections are always kept.
	maxUnsavedResults = 1024
	maxUnsavedBytes   = 32 << 20
)

type resultKey struct{ podcast, id string }

// resultStore holds what was found out and is not saved yet, and with which
// private values the stored texts of each podcast were compared.
//
// An entry stays until the catalogue has it, or until a newer one takes its
// place. Its lock may be taken while using the catalogue, and is never held
// while waiting for it or for another lock.
type resultStore struct {
	mu       sync.Mutex
	c        *catalogue
	files    map[resultKey]*fileResult // without a hash: the stored one is to be deleted
	pictures map[resultKey]*pictureResult
	accepted int // files with a hash
	bytes    int // of their texts
	texts    map[string]*textComparison

	wake    chan struct{}
	waiting []chan bool // for the end of the next attempt
	running chan struct{}
	stopped bool
	stop    context.CancelFunc
}

// textComparison is what the texts of a podcast are compared with. From the
// moment it is set, no text that was compared with something else counts.
type textComparison struct {
	busy    chan struct{} // full while they are compared
	context string
	done    bool
	private map[string]string // stored rows that hold something private now
	public  map[string]string // rows found out anew during the comparison
}

func (r fileResult) row() string { return r.hash + r.facts }

func (s *resultStore) textsOf(podcast string) *textComparison {
	t := s.texts[podcast]
	if t == nil {
		t = &textComparison{busy: make(chan struct{}, 1)}
		if s.texts == nil {
			s.texts = map[string]*textComparison{}
		}
		s.texts[podcast] = t
	}
	return t
}

func (s *resultStore) comparison(podcast string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.textsOf(podcast).busy
}

// beginComparison sets what counts from now on. It reports false if all texts
// were already compared with that.
func (s *resultStore) beginComparison(podcast, contextKey string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.textsOf(podcast)
	if t.done && t.context == contextKey {
		return false
	}
	t.context, t.done, t.private, t.public = contextKey, false, map[string]string{}, map[string]string{}
	return true
}

func (s *resultStore) notPublic(podcast, id string, r fileResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.textsOf(podcast); t.public[id] != r.row() {
		t.private[id] = r.row()
	}
}

func (s *resultStore) endComparison(podcast string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.textsOf(podcast)
	t.done, t.public = true, nil
}

func (s *resultStore) comparedWith(podcast, contextKey string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.textsOf(podcast).context == contextKey
}

// withoutPrivate takes the rows off that can't be used with these private
// values. They were read under the catalogue access that is still held, so
// none of them was saved after this comparison without passing it.
func (s *resultStore) withoutPrivate(podcast, contextKey string, rows map[string]fileResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.textsOf(podcast)
	compared := t.done && t.context == contextKey
	for id, r := range rows {
		if r.private && (!compared || t.private[id] == r.row()) {
			r.context = ""
			rows[id] = r // still tells that there is one
		}
	}
}

// file returns an unsaved entry. Entries are never changed, only replaced.
func (s *resultStore) file(podcast, id string) *fileResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.files[resultKey{podcast, id}]; r != nil && r.hash != "" {
		return r
	}
	return nil
}

func (s *resultStore) picture(podcast, hash string) (result pictureResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.pictures[resultKey{podcast, hash}]; r != nil {
		result = *r
	}
	return result
}

// keepFile takes a result to be saved. Texts count only if they were compared
// with what is private now.
func (s *resultStore) keepFile(c *catalogue, podcast, id string, r fileResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.private {
		t := s.textsOf(podcast)
		if t.context != r.context {
			return
		}
		if t.private[id] == r.row() {
			delete(t.private, id)
		}
		if t.public != nil {
			t.public[id] = r.row()
		}
		if r.compared == nil {
			return
		}
	}
	if old := s.files[resultKey{podcast, id}]; (old == nil || old.hash == "") && s.full() {
		return
	}
	s.setFile(c, resultKey{podcast, id}, &r)
}

// drop has the stored result of a file deleted. That is about the file, so it
// holds whenever private RSS was turned on.
func (s *resultStore) drop(c *catalogue, podcast, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setFile(c, resultKey{podcast, id}, &fileResult{})
}

func (s *resultStore) keepPicture(c *catalogue, podcast, hash string, r pictureResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := resultKey{podcast, hash}
	if old := s.pictures[key]; old != nil {
		r = r.merge(*old)
	} else if s.full() {
		return
	}
	if s.pictures == nil {
		s.pictures = map[resultKey]*pictureResult{}
	}
	s.pictures[key] = &r
	s.changed(c)
}

// The rest of the unexported steps need s.mu unless they say otherwise.

func (s *resultStore) full() bool {
	return s.accepted+len(s.pictures) >= maxUnsavedResults || s.bytes >= maxUnsavedBytes
}

func (s *resultStore) setFile(c *catalogue, key resultKey, r *fileResult) {
	s.removeFile(key)
	if s.files == nil {
		s.files = map[resultKey]*fileResult{}
	}
	s.files[key] = r
	if r.hash != "" {
		s.accepted++
		s.bytes += len(r.compared)
	}
	s.changed(c)
}

func (s *resultStore) removeFile(key resultKey) {
	if r := s.files[key]; r != nil {
		if r.hash != "" {
			s.accepted--
			s.bytes -= len(r.compared)
		}
		delete(s.files, key)
	}
}

// changed has the writer save what is there. It runs only while it has
// something to do.
func (s *resultStore) changed(c *catalogue) {
	s.c = c
	n := len(s.files) + len(s.pictures)
	if s.stopped {
		return // the last attempt takes it
	}
	if s.running == nil {
		var ctx context.Context
		ctx, s.stop = context.WithCancel(context.Background())
		s.running, s.wake = make(chan struct{}), make(chan struct{}, 1)
		go s.write(ctx, c, s.running, s.wake)
	}
	if n >= resultSaveCount || s.bytes >= resultSaveBytes {
		s.wakeUp()
	}
}

func (s *resultStore) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// write is the only writer of both tables while PodCairn runs.
func (s *resultStore) write(ctx context.Context, c *catalogue, ended, wake chan struct{}) {
	defer close(ended)
	defer c.stopOnFault("results of file checks")
	delay := resultSaveDelay
	for {
		pause := time.NewTimer(delay)
		select {
		case <-pause.C:
		case <-wake:
		case <-ctx.Done():
		}
		pause.Stop()
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		waiting := s.waiting
		s.waiting = nil
		s.mu.Unlock()
		limit, cancel := context.WithTimeout(ctx, resultSaveLimit)
		saved := s.save(limit, c)
		cancel()
		for _, done := range waiting {
			done <- saved
		}
		if saved {
			delay = resultSaveDelay
		} else {
			delay = min(2*delay, resultSaveRetry)
		}
		s.mu.Lock()
		if len(s.files)+len(s.pictures)+len(s.waiting) == 0 && ctx.Err() == nil {
			s.running = nil
			s.stop()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// finish waits until everything found out before is saved, or an attempt to do
// so has failed.
func (s *resultStore) finish(ctx context.Context) bool {
	s.mu.Lock()
	if len(s.files)+len(s.pictures) == 0 {
		s.mu.Unlock()
		return true
	}
	if s.stopped {
		s.mu.Unlock()
		return false
	}
	done := make(chan bool, 1)
	s.waiting = append(s.waiting, done)
	s.wakeUp()
	ended := s.running
	s.mu.Unlock()
	select {
	case saved := <-done:
		return saved
	case <-ended:
	case <-ctx.Done():
	}
	select {
	case saved := <-done: // the writer answered before it ended
		return saved
	default:
		return false
	}
}

// close ends the writer and saves what is left, within one time limit. It is
// called when everybody else has ended.
func (s *resultStore) close() {
	ctx, cancel := context.WithTimeout(context.Background(), resultSaveLimit)
	defer cancel()
	s.mu.Lock()
	s.stopped = true
	c, running := s.c, s.running
	if running != nil {
		s.stop()
	}
	s.mu.Unlock()
	if running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return
		}
	}
	if c != nil {
		s.save(ctx, c)
	}
}

// save takes no lock while it waits for the catalogue, so that everybody can
// go on finding things out.
func (s *resultStore) save(ctx context.Context, c *catalogue) bool {
	for !s.empty() {
		var files map[resultKey]*fileResult
		var pictures map[resultKey]*pictureResult
		e := c.write(ctx, func(tx *sql.Tx) error {
			// Taken only now, so that nothing older than what is there is saved.
			files, pictures = s.batch()
			return saveResults(ctx, tx, files, pictures, s.comparedWith)
		})
		if e != nil {
			if !errors.Is(e, errWriterBusy) && ctx.Err() == nil {
				slog.Warn("results of file checks not stored", "reason", failureReason(e), "action", "none; PodCairn tries again")
			}
			return false
		}
		s.saved(files, pictures)
		if len(files)+len(pictures) < resultSaveBatch {
			break // what was found out since can wait
		}
	}
	return true
}

// empty, batch and saved take s.mu themselves.
func (s *resultStore) empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.files)+len(s.pictures) == 0
}

func (s *resultStore) batch() (files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, pictures = map[resultKey]*fileResult{}, map[resultKey]*pictureResult{}
	for key, r := range s.files {
		if len(files) == resultSaveBatch {
			return files, pictures
		}
		files[key] = r
	}
	for key, r := range s.pictures {
		if len(files)+len(pictures) == resultSaveBatch {
			break
		}
		pictures[key] = r
	}
	return files, pictures
}

// saved removes what is still exactly as it was saved.
func (s *resultStore) saved(files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, r := range files {
		if s.files[key] == r {
			s.removeFile(key)
		}
	}
	for key, r := range pictures {
		if s.pictures[key] == r {
			delete(s.pictures, key)
		}
	}
}

// saveResults leaves out what no longer counts: results from before private RSS
// was turned off, texts compared with something else, and what belongs to a
// podcast that is gone.
func saveResults(ctx context.Context, tx *sql.Tx, files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult, comparedWith func(podcast, contextKey string) bool) error {
	keep, e := tx.PrepareContext(ctx, `INSERT INTO delivery_checks(podcast_id,object_id,sha256,rules,facts,stamp,compared) SELECT podcast_id,?4,?5,?6,?7,?8,?9 FROM rss_podcasts WHERE podcast_id=?1 AND activation_id=?2 AND EXISTS(SELECT 1 FROM rss_global WHERE activation_id=?3) ON CONFLICT(podcast_id,object_id) DO UPDATE SET sha256=excluded.sha256,rules=excluded.rules,facts=excluded.facts,stamp=excluded.stamp,compared=excluded.compared`)
	if e != nil {
		return e
	}
	defer keep.Close()
	drop, e := tx.PrepareContext(ctx, `DELETE FROM delivery_checks WHERE podcast_id=? AND object_id=?`)
	if e != nil {
		return e
	}
	defer drop.Close()
	for key, r := range files {
		switch {
		case r.hash == "":
			_, e = drop.ExecContext(ctx, key.podcast, key.id)
		case !r.private || comparedWith(key.podcast, r.context):
			_, e = keep.ExecContext(ctx, key.podcast, r.activation.podcast, r.activation.global, key.id, r.hash, deliveryRules, r.facts, r.stamp, r.compared)
		}
		if e != nil {
			return e
		}
	}
	// Each use of a picture is found out by itself, so one never clears the other.
	picture, e := tx.PrepareContext(ctx, `INSERT INTO picture_checks(podcast_id,sha256,rules,whole,servable) SELECT podcast_id,?2,?3,?4,?5 FROM podcasts WHERE podcast_id=?1 ON CONFLICT(podcast_id,sha256) DO UPDATE SET rules=excluded.rules,whole=CASE WHEN rules=excluded.rules THEN coalesce(excluded.whole,whole) ELSE excluded.whole END,servable=CASE WHEN rules=excluded.rules THEN coalesce(excluded.servable,servable) ELSE excluded.servable END`)
	if e != nil {
		return e
	}
	defer picture.Close()
	for key, r := range pictures {
		if _, e = picture.ExecContext(ctx, key.podcast, key.id, pictureRules, r[pictureWhole], r[pictureServable]); e != nil {
			return e
		}
	}
	return nil
}
