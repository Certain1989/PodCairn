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
	// picture is then examined again another time. Deletions must not get
	// lost: with more of them, all results of the podcast that has the most
	// are deleted instead.
	maxUnsavedResults   = 1024
	maxUnsavedBytes     = 32 << 20
	maxUnsavedDeletions = 4096

	// One transaction deletes no more than this for podcasts whose results
	// are all to go. The rest follows in the next ones.
	forgottenRows     = 4096
	forgottenPodcasts = 256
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
	lastEra  uint64

	// Podcasts whose stored results are all to be deleted, each with an era of
	// its own. Nothing newer is saved for them before that is done.
	forgotten map[string]uint64

	// Rows that the catalogue itself shows to be out of date. One statement
	// deletes them before anything newer is saved, so there can be any number.
	unreadRows bool            // of extras that a verification could not read before the start
	goneRows   map[string]bool // of files that a podcast no longer has

	failing bool // the last attempt has failed; the next one waits
	wake    chan struct{}
	waiting []chan bool // for the end of the next attempt
	running chan struct{}
	unread  func(podcast, id string) // see rssDelivery.unread
	stopped bool
	stop    context.CancelFunc
}

// textComparison is what the texts of a podcast are compared with. From the
// moment it is set, no text that was compared with something else counts.
// Only the feed or preparation of a podcast makes one, and the deletion of the
// podcast ends it. Everything else may come later, so it does without.
type textComparison struct {
	era     uint64        // see expire
	deleted uint64        // changes when a stored result is to be deleted
	busy    chan struct{} // full while they are compared
	context string
	done    bool
}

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
	t.context, t.done = contextKey, false
	return true
}

// notPublic has a stored result deleted whose texts hold something private now.
// A newer one goes as well, if there is one. The file is then examined again,
// also by feeds that read the result before: nobody could tell them later that
// the file has changed.
func (s *resultStore) notPublic(c *catalogue, podcast, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.texts[podcast]; t != nil {
		s.nextEra(podcast)
		s.deleteFile(c, podcast, id)
	}
}

func (s *resultStore) endComparison(podcast string, done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.texts[podcast]; t != nil {
		t.done = done
	}
}

// era changes when results that somebody has read or found out before no
// longer count.
func (s *resultStore) era(podcast string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.texts[podcast]; t != nil {
		return t.era
	}
	return 0
}

// expire ends the use of what feeds of a podcast know, because it is no longer
// remembered which of its files were rejected. What is stored still counts,
// apart from the rejections that are not saved yet.
func (s *resultStore) expire(podcast string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextEra(podcast)
}

func (s *resultStore) comparedWith(podcast, contextKey string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.texts[podcast]
	return t != nil && t.context == contextKey
}

// current turns the rows that were read into what counts now. What waits to be
// saved takes the place of a row, whether it can be used or not. Texts count
// only if they were compared with these private values. The catalogue access is
// still held, so none of the rows was saved after this comparison without
// passing it, and nothing was saved that they don't show.
func (s *resultStore) current(podcast, contextKey string, rows map[string]fileResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forgotten[podcast] != 0 {
		clear(rows)
	}
	for key, r := range s.files {
		switch {
		case key.podcast != podcast:
		case r.hash == "":
			delete(rows, key.id)
		default:
			newer := *r
			newer.compared = nil
			rows[key.id] = newer
		}
	}
	t := s.texts[podcast]
	compared := t != nil && t.done && t.context == contextKey
	for id, r := range rows {
		if r.private && !compared {
			r.context = ""
			rows[id] = r // still tells that there is one
		}
	}
}

// deletions returns the files whose stored results are still to be deleted, or
// that this holds for all files of the podcast. The number changes with every
// deletion.
func (s *resultStore) deletions(podcast string) (files []string, all bool, number uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, r := range s.files {
		if key.podcast == podcast && r.hash == "" {
			files = append(files, key.id)
		}
	}
	if t := s.texts[podcast]; t != nil {
		number = t.deleted
	}
	return files, s.forgotten[podcast] != 0, number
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
		t := s.texts[podcast]
		if t == nil || t.context != r.context || r.compared == nil {
			return
		}
	}
	more := len(r.compared)
	if old := s.files[resultKey{podcast, id}]; old != nil && old.hash != "" {
		if old.activation != r.activation && old.order > r.order {
			return // private RSS was turned on again since r was begun
		}
		more -= len(old.compared)
	} else if s.full() {
		return
	}
	if more > 0 && s.bytes+more > maxUnsavedBytes {
		return
	}
	s.setFile(c, resultKey{podcast, id}, &r)
}

// drop has the stored result of a file deleted. That is about the file, so it
// holds whenever private RSS was turned on.
func (s *resultStore) drop(c *catalogue, podcast, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteFile(c, podcast, id)
}

// unreadExtra is told about every extra that a verification could not read.
func (s *resultStore) unreadExtra(c *catalogue, podcast, id string) {
	s.mu.Lock()
	tell := s.unread
	s.mu.Unlock()
	if tell != nil {
		tell(podcast, id)
	} else {
		s.drop(c, podcast, id)
	}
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

// retire lets go of everything about a podcast that was deleted, with all that
// was stored for it. No feed of it is running any more. Work that has outlived
// its request can still add something, which then finds nothing to change.
func (s *resultStore) retire(podcast string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.texts, podcast)
	delete(s.forgotten, podcast)
	delete(s.goneRows, podcast)
	for key := range s.files {
		if key.podcast == podcast {
			s.removeFile(key)
		}
	}
	for key := range s.pictures {
		if key.podcast == podcast {
			delete(s.pictures, key)
		}
	}
}

// The rest of the unexported steps need s.mu unless they say otherwise.

// deleteFile has a stored result deleted, or all of the podcast with the most
// deletions if there are too many.
func (s *resultStore) deleteFile(c *catalogue, podcast, id string) {
	key := resultKey{podcast, id}
	if s.files[key] == nil && s.forgotten[podcast] != 0 {
		return // all of them are deleted
	}
	if r := s.files[key]; r != nil && r.hash != "" {
		s.lost(podcast) // a stored one counts when it is deleted, see saveSome
	}
	s.setFile(c, key, &fileResult{})
	if len(s.files)-s.accepted <= maxUnsavedDeletions {
		return
	}
	rejected, most := map[string]int{}, podcast
	for key, r := range s.files {
		if r.hash == "" {
			if rejected[key.podcast]++; rejected[key.podcast] > rejected[most] {
				most = key.podcast
			}
		}
	}
	s.forget(c, most)
}

// lost counts a result that is gone. A file without one loses nothing, however
// often it is rejected.
func (s *resultStore) lost(podcast string) {
	if t := s.texts[podcast]; t != nil {
		t.deleted++
	}
}

// forget has everything deleted that is stored for a podcast, instead of
// remembering which of it. Its files are then examined again. What was found
// out and is not saved yet stays: it is saved after that.
func (s *resultStore) forget(c *catalogue, podcast string) {
	era := s.nextEra(podcast)
	s.lost(podcast)
	for key, r := range s.files {
		if key.podcast == podcast && r.hash == "" {
			s.removeFile(key)
		}
	}
	if s.forgotten == nil {
		s.forgotten = map[string]uint64{}
	}
	s.forgotten[podcast] = era
	s.changed(c)
}

// nextEra begins one. Without a record of the podcast, no feed knows anything.
func (s *resultStore) nextEra(podcast string) uint64 {
	s.lastEra++
	if t := s.texts[podcast]; t != nil {
		t.era = s.lastEra
	}
	return s.lastEra
}

// nextOrder is taken while reading what private RSS was turned on with.
func (s *resultStore) nextOrder() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastEra++
	return s.lastEra
}

func (s *resultStore) unsaved() int {
	n := len(s.files) + len(s.pictures) + len(s.forgotten) + len(s.goneRows)
	if s.unreadRows {
		n++
	}
	return n
}

func (s *resultStore) full() bool {
	return s.accepted+len(s.pictures) >= maxUnsavedResults || s.bytes >= maxUnsavedBytes
}

func (s *resultStore) setFile(c *catalogue, key resultKey, r *fileResult) {
	if old := s.files[key]; old != nil {
		r.ends = old.ends || old.hash == ""
	}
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
	n := s.unsaved()
	if s.stopped {
		return // the last attempt takes it
	}
	if s.running == nil {
		var ctx context.Context
		ctx, s.stop = context.WithCancel(context.Background())
		s.running, s.wake = make(chan struct{}), make(chan struct{}, 1)
		go s.write(ctx, c, s.running, s.wake)
	}
	if !s.failing && (n >= resultSaveCount || s.bytes >= resultSaveBytes) {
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
	delay, called := resultSaveDelay, wake
	for {
		pause := time.NewTimer(delay)
		select {
		case <-pause.C:
		case <-called:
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
			delay, called = resultSaveDelay, wake
		} else {
			// Nobody can shorten the pause after a failed attempt.
			delay, called = min(2*delay, resultSaveRetry), nil
		}
		s.mu.Lock()
		s.failing = !saved
		if s.failing {
			s.answer(false)
		}
		if saved && s.unsaved()+len(s.waiting) == 0 && ctx.Err() == nil {
			s.running = nil
			s.stop()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// answer tells everybody who waits how the last attempt ended.
func (s *resultStore) answer(saved bool) {
	for _, done := range s.waiting {
		done <- saved
	}
	s.waiting = nil
}

// finish waits until everything found out before is saved, or an attempt to do
// so has failed. In the pause after that nobody waits.
func (s *resultStore) finish(ctx context.Context) bool {
	s.mu.Lock()
	if s.unsaved() == 0 {
		s.mu.Unlock()
		return true
	}
	if s.stopped || s.failing {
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
		more, e := s.saveSome(ctx, c)
		if e != nil {
			if !errors.Is(e, errWriterBusy) && ctx.Err() == nil {
				slog.Warn("results of file checks not stored", "reason", failureReason(e), "action", "none; PodCairn tries again")
			}
			return false
		}
		if !more {
			break // what was found out since can wait
		}
	}
	return true
}

// saveSome is one transaction. It deletes for some podcasts and saves for the
// others, so that neither has to wait for the other. What it saves is taken
// only when it has the catalogue, so that nothing older than what is there is
// saved.
func (s *resultStore) saveSome(ctx context.Context, c *catalogue) (more bool, e error) {
	var deleting bool
	var forgotten map[string]uint64
	var files map[resultKey]*fileResult
	var pictures map[resultKey]*pictureResult
	var lost []string // podcasts, once for each result
	unread, gone := s.outdated()
	if unread || gone != "" {
		if e = c.write(ctx, func(tx *sql.Tx) (e error) { more, e = deleteOutdated(ctx, tx, gone); return e }); e != nil {
			return false, e
		}
		if !more {
			s.outdatedDeleted(gone)
		}
		return true, nil
	}
	e = c.write(ctx, func(tx *sql.Tx) error {
		forgotten = s.toForget()
		deleting = len(forgotten) != 0
		if e := deleteForgotten(ctx, tx, forgotten); e != nil {
			return e
		}
		files, pictures = s.batch()
		var e error
		lost, e = saveResults(ctx, tx, files, pictures, s.comparedWith)
		return e
	})
	if e != nil {
		return false, e
	}
	s.saved(forgotten, files, pictures, lost)
	return deleting || len(files)+len(pictures) == resultSaveBatch, nil
}

const unreadRowsSQL = `SELECT c.rowid FROM companion_file_observations v INDEXED BY companion_file_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id JOIN delivery_checks c ON c.podcast_id=a.podcast_id AND c.object_id=a.asset_id WHERE v.status!='verified' AND v.status='unreadable'`

// endUnread ends the stored results of extras that a verification could not
// read. The process may have ended before they were deleted. Until that is done
// nobody uses them. Nothing is saved before it, so everything newer counts.
func (s *resultStore) endUnread(ctx context.Context, c *catalogue) error {
	var some bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(`+unreadRowsSQL+`)`).Scan(&some)
	}); e != nil || !some {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unreadRows = true
	s.changed(c)
	return nil
}

func (s *resultStore) unreadLeft() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unreadRows
}

// dropGone has the results of files deleted that a podcast no longer has.
func (s *resultStore) dropGone(ctx context.Context, c *catalogue, podcast string) {
	var some bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(`+goneRowsSQL+`)`, podcast).Scan(&some)
	}); e != nil || !some {
		return // the next preparation looks again
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goneRows == nil {
		s.goneRows = map[string]bool{}
	}
	s.goneRows[podcast] = true
	s.changed(c)
}

func (s *resultStore) outdated() (unread bool, gone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadRows {
		return true, ""
	}
	for podcast := range s.goneRows {
		return false, podcast
	}
	return false, ""
}

func (s *resultStore) outdatedDeleted(gone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gone == "" {
		s.unreadRows = false
	} else if delete(s.goneRows, gone); len(s.goneRows) == 0 {
		s.goneRows = nil
	}
}

const goneRowsSQL = `SELECT rowid FROM delivery_checks WHERE podcast_id=? AND NOT EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=object_id) AND NOT EXISTS(SELECT 1 FROM companion_assets a WHERE a.asset_id=object_id)`

// deleteOutdated deletes the rows of files that are gone from a podcast, or
// without one those of unread extras.
func deleteOutdated(ctx context.Context, tx *sql.Tx, gone string) (more bool, e error) {
	query, args := unreadRowsSQL, []any{}
	if gone != "" {
		query, args = goneRowsSQL, []any{gone}
	}
	result, e := tx.ExecContext(ctx, `DELETE FROM delivery_checks WHERE rowid IN (`+query+` LIMIT ?)`, append(args, forgottenRows)...)
	if e != nil {
		return false, e
	}
	n, e := result.RowsAffected()
	return n == forgottenRows, e
}

// empty, toForget, batch and saved take s.mu themselves.
func (s *resultStore) empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsaved() == 0
}

func (s *resultStore) toForget() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	some := map[string]uint64{}
	for podcast, era := range s.forgotten {
		if len(some) == forgottenPodcasts {
			break
		}
		some[podcast] = era
	}
	return some
}

// batch leaves out the files of podcasts whose stored results are still to be
// deleted.
func (s *resultStore) batch() (files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, pictures = map[resultKey]*fileResult{}, map[resultKey]*pictureResult{}
	for key, r := range s.files {
		if len(files) == resultSaveBatch {
			return files, pictures
		}
		if s.forgotten[key.podcast] == 0 {
			files[key] = r
		}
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
func (s *resultStore) saved(forgotten map[string]uint64, files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult, lost []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, podcast := range lost {
		s.lost(podcast)
	}
	for podcast, era := range forgotten {
		if s.forgotten[podcast] == era {
			delete(s.forgotten, podcast)
		}
	}
	for key, r := range files {
		// If everything of the podcast is to be deleted since, its row goes too
		// and is saved again after that.
		if s.files[key] == r && s.forgotten[key.podcast] == 0 {
			s.removeFile(key)
		}
	}
	for key, r := range pictures {
		if s.pictures[key] == r {
			delete(s.pictures, key)
		}
	}
	// An emptied map keeps its memory.
	if len(s.forgotten) == 0 {
		s.forgotten = nil
	}
	if len(s.files) == 0 {
		s.files = nil
	}
	if len(s.pictures) == 0 {
		s.pictures = nil
	}
}

// deleteForgotten deletes up to a limit. Podcasts that it doesn't finish are
// taken out of the map.
func deleteForgotten(ctx context.Context, tx *sql.Tx, forgotten map[string]uint64) error {
	left := int64(forgottenRows)
	for podcast := range forgotten {
		if left == 0 {
			delete(forgotten, podcast)
			continue
		}
		result, e := tx.ExecContext(ctx, `DELETE FROM delivery_checks WHERE rowid IN (SELECT rowid FROM delivery_checks WHERE podcast_id=? LIMIT ?)`, podcast, left)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if left -= n; left == 0 {
			delete(forgotten, podcast) // there may be more
		}
	}
	return nil
}

// saveResults leaves out what no longer counts: results from before private RSS
// was turned off, texts compared with something else, and what belongs to a
// podcast that is gone. If the row was to be deleted before such a result came,
// that is done now. Otherwise the row stays: it can be from after the change.
func saveResults(ctx context.Context, tx *sql.Tx, files map[resultKey]*fileResult, pictures map[resultKey]*pictureResult, comparedWith func(podcast, contextKey string) bool) (lost []string, e error) {
	keep, e := tx.PrepareContext(ctx, `INSERT INTO delivery_checks(podcast_id,object_id,sha256,rules,facts,stamp,compared) SELECT podcast_id,?4,?5,?6,?7,?8,?9 FROM rss_podcasts WHERE podcast_id=?1 AND activation_id=?2 AND EXISTS(SELECT 1 FROM rss_global WHERE activation_id=?3) ON CONFLICT(podcast_id,object_id) DO UPDATE SET sha256=excluded.sha256,rules=excluded.rules,facts=excluded.facts,stamp=excluded.stamp,compared=excluded.compared`)
	if e != nil {
		return nil, e
	}
	defer keep.Close()
	drop, e := tx.PrepareContext(ctx, `DELETE FROM delivery_checks WHERE podcast_id=? AND object_id=?`)
	if e != nil {
		return nil, e
	}
	defer drop.Close()
	for key, r := range files {
		if r.hash != "" && (!r.private || comparedWith(key.podcast, r.context)) {
			result, e := keep.ExecContext(ctx, key.podcast, r.activation.podcast, r.activation.global, key.id, r.hash, deliveryRules, r.facts, r.stamp, r.compared)
			if e != nil {
				return nil, e
			}
			if n, e := result.RowsAffected(); e != nil {
				return nil, e
			} else if n != 0 {
				continue
			}
		}
		if r.hash != "" && !r.ends {
			continue
		}
		result, e := drop.ExecContext(ctx, key.podcast, key.id)
		if e != nil {
			return nil, e
		}
		if n, e := result.RowsAffected(); e != nil {
			return nil, e
		} else if n != 0 {
			lost = append(lost, key.podcast)
		}
	}
	// Each use of a picture is found out by itself, so one never clears the other.
	picture, e := tx.PrepareContext(ctx, `INSERT INTO picture_checks(podcast_id,sha256,rules,whole,servable) SELECT podcast_id,?2,?3,?4,?5 FROM podcasts WHERE podcast_id=?1 ON CONFLICT(podcast_id,sha256) DO UPDATE SET rules=excluded.rules,whole=CASE WHEN rules=excluded.rules THEN coalesce(excluded.whole,whole) ELSE excluded.whole END,servable=CASE WHEN rules=excluded.rules THEN coalesce(excluded.servable,servable) ELSE excluded.servable END`)
	if e != nil {
		return nil, e
	}
	defer picture.Close()
	for key, r := range pictures {
		if _, e = picture.ExecContext(ctx, key.podcast, key.id, pictureRules, r[pictureWhole], r[pictureServable]); e != nil {
			return nil, e
		}
	}
	return lost, nil
}
