package podcairn

import (
	"bytes"
	"compress/flate"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Before a file is listed in the private feed, its tags, texts and pictures
// are read and compared with everything that is private about the podcast.
// For a large archive on a hard disk that takes longer than an app waits, so
// what was found is kept in the catalogue while private RSS is on: which file
// was examined, and which texts were compared. When the podcast gets another
// private value, all stored texts are compared again with all private values.
// Whatever doesn't pass, or belongs to other bytes, is read again from the
// file. Only the list in the feed relies on this: a file is examined again
// before it is sent.
//
// deliveryRules is the revision of that examination. Raise it when an
// inspector refuses more, or compares more or other texts, than before.
const deliveryRules = 1

const (
	// The texts of one file. The result for a file with more is not stored.
	maxComparedText = 1 << 20
	comparedRowPage = 64
)

// comparedText records what an inspection compares with private values. An
// inspection that accepts a file has found none of it to be private. With
// other private values it would accept the file again if that is still so,
// because nothing else in an inspection depends on them. What it depends on
// besides them is in recordingFacts.
type comparedText struct {
	texts, urls []string
	seen        map[string]bool
	size        int
	over        bool
}

func (c *comparedText) add(list *[]string, kind, s string) {
	if c.over || c.seen[kind+s] {
		return
	}
	if c.size += len(s); c.size > maxComparedText {
		*c = comparedText{over: true}
		return
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[kind+s] = true
	*list = append(*list, s)
}

func (c *comparedText) text(s string) {
	if c != nil && s != "" {
		c.add(&c.texts, "t", s)
	}
}

func (c *comparedText) url(s string) {
	if c != nil {
		c.add(&c.urls, "u", s)
	}
}

// A compressor takes far longer to set up than to pack a short text.
var packers = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(io.Discard, flate.DefaultCompression)
	return w
}}

// pack returns the stored form: the lists as counted, length-prefixed bytes,
// compressed. The texts need not be valid UTF-8.
func (c *comparedText) pack(guid string) []byte {
	if c == nil || c.over {
		return nil
	}
	var b bytes.Buffer
	w := packers.Get().(*flate.Writer)
	defer packers.Put(w)
	w.Reset(&b)
	number := func(n int) { _, _ = w.Write(binary.AppendUvarint(nil, uint64(n))) }
	for _, list := range [][]string{{guid}, c.texts, c.urls} {
		number(len(list))
		for _, s := range list {
			number(len(s))
			_, _ = io.WriteString(w, s)
		}
	}
	if w.Close() != nil {
		return nil
	}
	return b.Bytes()
}

func unpackCompared(packed []byte) (guid string, texts, urls []string, ok bool) {
	b, e := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(packed)), 8*maxComparedText))
	if e != nil {
		return "", nil, nil, false
	}
	number := func() (int, bool) {
		n, size := binary.Uvarint(b)
		if size <= 0 || n > uint64(len(b)-size) {
			return 0, false
		}
		b = b[size:]
		return int(n), true
	}
	var lists [3][]string
	for i := range lists {
		count, ok := number()
		if !ok {
			return "", nil, nil, false
		}
		for range count {
			n, ok := number()
			if !ok {
				return "", nil, nil, false
			}
			lists[i] = append(lists[i], string(b[:n]))
			b = b[n:]
		}
	}
	if len(b) != 0 || len(lists[0]) != 1 {
		return "", nil, nil, false
	}
	return lists[0][0], lists[1], lists[2], true
}

// stillPublic compares the texts of an earlier inspection with what is private
// now. Every doubt is a no, and the file is then read.
func stillPublic(ctx context.Context, meta *PodcastMeta, packed []byte) bool {
	guid, texts, urls, ok := unpackCompared(packed)
	if !ok {
		return false
	}
	m := *meta
	m.compared, m.episodeGUID = nil, guid
	for _, s := range texts {
		if metadataContainsSecret(ctx, &m, s) {
			return false
		}
	}
	for _, s := range urls {
		if metadataKnownURL(ctx, &m, s) {
			return false
		}
	}
	return ctx.Err() == nil
}

// fileResult says that a file with these bytes passed its inspection.
type fileResult struct {
	hash, facts, stamp string
	private            bool   // depends on what is private
	context            string // then: what was private when it was compared last
	compared           []byte // then: the compared texts, unless there are too many
	activation         rssActivation
	ends               bool // the stored row was to be deleted before this came
}

// rssActivation is what private RSS was turned on with, for all podcasts and
// for one. Stored results end with it.
type rssActivation struct{ global, podcast string }

// fileLook is what this process knows about a file, whoever looked at it.
type fileLook struct {
	podcast  string
	change   *rssChangeToken // its state at the last finished look
	rejected bool            // missing or changed; only a newer result clears that
	stamp    string          // the state of an extra that was accepted last
	large    *fileResult     // a result whose texts are too many to be stored
}

// feedChecks is what one feed, or one step of the preparation, knows about the
// files of its podcast: what was stored when it began and what it found out
// itself. Others may find out at any time that a file has changed. So whether
// a result can be used is decided in one step in usable, together with what
// the whole process knows. A nil value knows nothing.
//
// Locks are taken in this order: the podcast, the comparison of its texts,
// d.mu, the result store. Nobody waits for the catalogue with one of the last
// two.
type feedChecks struct {
	d       *rssDelivery
	podcast string
	began   rssActivation
	context string // what is private in this feed
	overlap int    // see disclosureOverlap

	// The rest needs d.mu.
	stored map[string]fileResult
	own    map[string]fileResult
	look   time.Duration // left for looking at files whose result is stored
	unseen bool          // a file was listed without looking at it
	era    uint64        // of what stored and own hold, see resultStore.expire
}

type feedChecksKey struct{}

func feedChecksOf(ctx context.Context) *feedChecks {
	v, _ := ctx.Value(feedChecksKey{}).(*feedChecks)
	return v
}

// withFeedChecks offers the stored results to the checks of a feed, compared
// with what meta says is private. look limits the time for opening files that
// have one; after that they are listed as they were seen last.
func (d *rssDelivery) withFeedChecks(ctx context.Context, podcast string, meta *PodcastMeta, contextKey string, look time.Duration) (context.Context, *feedChecks) {
	var v *feedChecks
	if !meta.MetadataContextRestricted && meta.metadataClassified && d.compareTexts(ctx, podcast, meta, contextKey) == nil {
		v = &feedChecks{d: d, podcast: podcast, context: contextKey, overlap: disclosureOverlap(meta), stored: map[string]fileResult{}, own: map[string]fileResult{}, look: look, era: d.roots.results.era(podcast)}
	}
	pictures := &pictureResults{roots: d.roots, podcast: podcast, known: map[string]pictureResult{}}
	if e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		if v != nil {
			if e := v.load(ctx, q); e != nil {
				return e
			}
		}
		return pictures.load(ctx, q)
	}); e != nil {
		return d.roots.withPictureResults(ctx, podcast), nil
	}
	ctx = context.WithValue(ctx, pictureResultsKey{}, pictures)
	if v != nil {
		ctx = context.WithValue(ctx, feedChecksKey{}, v)
	}
	return ctx, v
}

// load reads what is stored. Texts that hold something private now are left
// out, and all of them if another comparison has begun meanwhile.
func (v *feedChecks) load(ctx context.Context, q *sql.Conn) error {
	if e := q.QueryRowContext(ctx, `SELECT g.activation_id,p.activation_id FROM rss_global g JOIN rss_podcasts p WHERE p.podcast_id=?`, v.podcast).Scan(&v.began.global, &v.began.podcast); e != nil {
		return e
	}
	rows, e := q.QueryContext(ctx, `SELECT object_id,sha256,facts,stamp,compared IS NOT NULL FROM delivery_checks WHERE podcast_id=? AND rules=?`, v.podcast, deliveryRules)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		r := fileResult{activation: v.began}
		if e = rows.Scan(&id, &r.hash, &r.facts, &r.stamp, &r.private); e != nil {
			return e
		}
		if r.private {
			r.context = v.context
		}
		v.stored[id] = r
	}
	if e = rows.Err(); e == nil {
		v.d.roots.results.current(v.podcast, v.context, v.stored)
	}
	return e
}

// compareTexts compares every stored text with what is private now, unless
// that was done. Results with texts can't be used until it has ended.
func (d *rssDelivery) compareTexts(ctx context.Context, podcast string, meta *PodcastMeta, contextKey string) (result error) {
	store := &d.roots.results
	busy := store.comparison(podcast)
	select {
	case busy <- struct{}{}:
		defer func() { <-busy }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !store.beginComparison(podcast, contextKey) {
		return nil
	}
	defer func() { store.endComparison(podcast, result == nil) }()
	type row struct {
		id string
		fileResult
	}
	for after, more := "", true; more; {
		var page []row
		if e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT object_id,sha256,facts,compared FROM delivery_checks WHERE podcast_id=? AND rules=? AND object_id>? AND compared IS NOT NULL ORDER BY object_id LIMIT ?`, podcast, deliveryRules, after, comparedRowPage)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r row
				if e = rows.Scan(&r.id, &r.hash, &r.facts, &r.compared); e != nil {
					return e
				}
				page = append(page, r)
			}
			return rows.Err()
		}); e != nil {
			return e
		}
		for _, r := range page {
			public := stillPublic(ctx, meta, r.compared)
			if e := ctx.Err(); e != nil {
				return e
			}
			if !public {
				store.notPublic(d.roots.catalogue, podcast, r.id)
			}
			after = r.id
		}
		more = len(page) == comparedRowPage
	}
	return nil
}

// recordingFacts names everything besides the bytes and what is private that
// the inspection of a recording depends on. With strict metadata it refuses
// whatever it does not interpret, private or not.
func recordingFacts(f rssFile) string {
	m, kind := f.proofMeta, "recording"
	if !m.descriptiveMetadata {
		kind = "recording, pictures limited" // since it also refuses those that take too long
	}
	return catalogueDigest(fmt.Appendf(nil, "%s\x00%t\x00%t\x00%t\x00%s\x00%s\x00%s\x00%v\x00%d\x00%d\x00%q", kind, m.descriptiveMetadata, m.metadataClassified, m.MetadataHistoryUnknown, f.copyHash(), f.mime, filepath.Ext(f.reserved()), f.published.ms, f.published.subms, f.ordinal, f.guid))
}

// textFacts does the same for a transcript or a chapter document. Transcripts
// are compared in windows, whose overlap depends on the longest private value:
// texts of narrower windows could miss a longer value between two of them.
// What a chapter document leaves out is worked out when it is sent. Very large
// ones have a limit on what remains, so they have no facts and no stored result.
func (v *feedChecks) textFacts(a companionRSSRef, representation string, size int64) string {
	if v == nil || v.overlap == 0 || size <= 0 || a.kind != "transcript" && (a.kind != "chapters" || size > maxCompanionBytes) {
		return ""
	}
	return catalogueDigest(fmt.Appendf(nil, "text\x00%s\x00%q\x00%d", a.kind, representation, v.overlap))
}

// deliveredTextMIME is the type in which an accepted text file is delivered.
func deliveredTextMIME(kind, representation string) string {
	typ, _, _ := mime.ParseMediaType(representation)
	switch {
	case kind == "chapters":
		return "application/json+chapters"
	case typ == "text/vtt":
		return typ
	case subtitleMIME(typ):
		return "application/x-subrip"
	case typ == "application/json" || typ == "application/json+transcript":
		return "application/json"
	}
	return "text/plain; charset=utf-8"
}

// The check of a picture depends on its bytes alone, see picture_checks.go.
// Its row says in which state the file had these bytes.
var pictureFacts = catalogueDigest([]byte("picture"))

// renew lets go of what no longer counts. The files are then examined again.
// The caller holds d.mu.
func (v *feedChecks) renew() {
	if era := v.d.roots.results.era(v.podcast); era != v.era {
		v.era = era
		v.stored, v.own = map[string]fileResult{}, map[string]fileResult{} // an emptied map keeps its memory
	}
}

// setLook remembers a look. The number of them is limited. The caller holds
// d.mu.
func (d *rssDelivery) setLook(podcast, id string, look fileLook) {
	look.podcast = podcast
	if d.looks.entries[id] == nil && len(d.looks.entries) >= d.looks.limit {
		d.forgetOldestLook()
	}
	d.looks.put(id, look)
}

// forgetOldestLook makes room for another one. If the look says that the file
// is missing or changed, what it kept others from using is not used any more
// either. The caller holds d.mu.
func (d *rssDelivery) forgetOldestLook() {
	oldest := d.looks.order.Back().Value.(rssEvidenceEntry[string, fileLook])
	d.looks.remove(oldest.key)
	podcast, change := oldest.value.podcast, oldest.value.change
	_, changed := d.changes.state(change)
	if !oldest.value.rejected && !changed {
		return
	}
	if !oldest.value.rejected {
		d.roots.results.drop(d.roots.catalogue, podcast, oldest.key)
	}
	d.roots.results.expire(podcast)
	// That covers its other rejected files, too.
	for id, e := range d.looks.entries {
		if v := e.Value.(rssEvidenceEntry[string, fileLook]).value; v.podcast == podcast && v.rejected {
			d.looks.remove(id)
		}
	}
}

// A result says that a file with these bytes passes under these facts and with
// these private values. A newer one with others doesn't make that wrong. What
// does is told to all feeds: a file that is missing or changed by reject, and a
// text that is private now by notPublic. So a feed goes on with what it read.
//
// usable returns the result for a file with these bytes and facts if it can be
// used now, and whether the file is known to be unchanged since the last look.
// If nobody knows that, the result can be used, but the file is still to be
// looked at. With opened, the caller has checked the bytes of the open file
// itself. The caller holds d.mu.
func (v *feedChecks) usable(id, hash, facts string, opened bool) (r fileResult, seen, ok bool) {
	v.renew()
	look, _ := v.d.looks.get(id)
	if look.rejected {
		return r, false, false
	}
	if !opened && look.change != nil {
		var changed bool
		if seen, changed = v.d.changes.state(look.change); changed {
			return r, false, false
		}
	}
	store := &v.d.roots.results
	fits := func(r fileResult) bool {
		return r.hash == hash && r.facts == facts && r.activation == v.began && (!r.private || r.context == v.context)
	}
	if r = v.own[id]; fits(r) {
		return r, seen, true
	}
	if unsaved := store.file(v.podcast, id); unsaved != nil && fits(*unsaved) {
		return *unsaved, seen, true
	}
	if look.large != nil && fits(*look.large) {
		return *look.large, seen, true
	}
	if r = v.stored[id]; fits(r) {
		return r, seen, true
	}
	return fileResult{}, false, false
}

// knows reports whether there is a result for a file, whether it can be used
// or not. The caller holds d.mu.
func (v *feedChecks) knows(id string) bool {
	v.renew()
	look, _ := v.d.looks.get(id)
	return v.own[id].hash != "" || v.stored[id].hash != "" || look.large != nil || v.d.roots.results.file(v.podcast, id) != nil
}

// rejectLooks ends the use of every result for a file that is missing or has
// other bytes, for all feeds at once and until a newer look accepts the file.
//
// Another check may have accepted the file after this was found out. Its result
// stays, unless the file is known to have changed again. If the finding itself
// is without a token, the file must still be watched, because it may have gone
// after that check. For the same reason whoever finds something out rejects the
// results once, and no caller does so again later. The caller holds d.mu.
func (d *rssDelivery) rejectLooks(podcast, id string, at foundAt) {
	look, _ := d.looks.get(id)
	if look.rejected {
		return
	}
	if look.change != nil && look.change.order > at.last {
		if current, changed := d.changes.state(look.change); current || at.watched && !changed {
			return
		}
	}
	look.rejected, look.large, look.stamp = true, nil, ""
	d.setLook(podcast, id, look)
	d.roots.results.drop(d.roots.catalogue, podcast, id)
}

// unread ends all that was found out about an extra which a verification could
// not read, with the observation that all of it depends on. So nobody lists the
// extra before somebody has read it again, even if the file can be opened and
// has not changed.
func (d *rssDelivery) unread(podcast, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.changes.forget(companionFilename(id))
	d.rejectLooks(podcast, id, foundAt{last: d.changes.order})
}

// endUnreadExtras does the same at the start for what is stored. The process may
// have ended before that was deleted.
func endUnreadExtras(ctx context.Context, r *archiveRoots) error {
	return r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT c.podcast_id,c.object_id FROM companion_file_observations v INDEXED BY companion_file_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id JOIN delivery_checks c ON c.podcast_id=a.podcast_id AND c.object_id=a.asset_id WHERE v.status!='verified' AND v.status='unreadable'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var podcast, id string
			if e = rows.Scan(&podcast, &id); e != nil {
				return e
			}
			r.results.drop(r.catalogue, podcast, id)
		}
		return rows.Err()
	})
}

// rejectStamp ends the results of an extra that is not in the state named by the
// result of this feed. now is the state of its open file f. If another check has
// accepted the file in that state, only this feed's own result is out of date.
// Without a result this says nothing about the file.
func (v *feedChecks) rejectStamp(id, now string, f *intentFile) {
	if v == nil {
		return
	}
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	if !v.knows(id) {
		return
	}
	if look, _ := v.d.looks.get(id); look.stamp != "" && look.stamp == now {
		delete(v.own, id)
		delete(v.stored, id)
		return
	}
	v.d.rejectLooks(v.podcast, id, f.change.found())
}

// accept takes a positive result for the open file f, unless the file has
// changed meanwhile. The caller holds d.mu.
func (v *feedChecks) accept(id string, r fileResult, f *intentFile) {
	d := v.d
	if !d.changes.valid(f.change) {
		return
	}
	r.activation = v.began
	if r.private {
		r.context = v.context
	}
	look := fileLook{change: f.change, stamp: r.stamp}
	if r.private && r.compared == nil {
		look.large = &r
	}
	d.setLook(v.podcast, id, look)
	d.roots.results.keepFile(d.roots.catalogue, v.podcast, id, r)
	r.compared = nil
	v.renew()
	v.own[id] = r
}

// covers reports whether a result for item can be used in this feed at all.
func (v *feedChecks) covers(item rssFile) bool {
	return v != nil && !item.restricted && item.proofMeta != nil && item.proofContext == v.context
}

// allows reports whether an open recording with the bytes and circumstances of
// item passed its inspection and still does with what is private now. The
// caller holds d.mu.
func (v *feedChecks) allows(item rssFile) bool {
	if !v.covers(item) {
		return false
	}
	_, _, ok := v.usable(item.id, item.hash, recordingFacts(item), true)
	return ok
}

// unopened reports whether an allowed recording can be listed without looking
// at its file. Its bytes were complete when the file had its recorded state.
func (v *feedChecks) unopened(item rssFile) bool {
	return v.covers(item) && item.stamp != "" && !v.hasTime() && v.skip(item.id, item.hash, recordingFacts(item), false)
}

// hasTime reports whether files that have a result are still looked at.
func (v *feedChecks) hasTime() bool {
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	return v.look > 0
}

// skip leaves out the look at a file that has a result.
func (v *feedChecks) skip(id, hash, facts string, stamped bool) bool {
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	r, seen, ok := v.usable(id, hash, facts, false)
	if !ok || stamped && r.stamp == "" {
		return false
	}
	v.unseen = v.unseen || !seen
	return true
}

// looked takes the time for one opened file with a result from what is left,
// and remembers the state in which it was seen, for an extra with its stamp.
func (v *feedChecks) looked(id, stamp string, start time.Time, f *intentFile) {
	if v == nil {
		return
	}
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	if !v.knows(id) {
		return
	}
	v.look -= time.Since(start)
	if v.d.changes.valid(f.change) {
		look, _ := v.d.looks.get(id)
		look.change, look.stamp = f.change, stamp
		v.d.setLook(v.podcast, id, look)
	}
}

// extraStamp returns the state in which the file of an extra had its bytes, if
// these passed their check under the same circumstances.
func (v *feedChecks) extraStamp(id, hash, facts string) string {
	if v == nil {
		return ""
	}
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	return v.stamp(id, hash, facts)
}

// stamp is extraStamp for a caller that holds d.mu.
func (v *feedChecks) stamp(id, hash, facts string) string {
	if v == nil || facts == "" {
		return ""
	}
	r, _, _ := v.usable(id, hash, facts, true)
	return r.stamp
}

// unopenedExtra is unopened for a picture, transcript or chapter document.
func (v *feedChecks) unopenedExtra(ctx context.Context, id, hash, facts string) bool {
	if v == nil || facts == "" || v.hasTime() {
		return false
	}
	return (facts != pictureFacts || knownPicture(ctx, pictureServable, hash)) && v.skip(id, hash, facts, true)
}

// exactPicture verifies the open picture of a chapter, for a feed or for a
// request of the chapters alone, which has no checks.
func (d *rssDelivery) exactPicture(ctx context.Context, checks *feedChecks, podcast string, f *intentFile, c companionFileClaim, start time.Time) error {
	stamp := checks.extraStamp(c.id, c.hash, pictureFacts)
	if same, now, e := d.trustState(f, c.hash, stamp); e != nil {
		return d.settled(f, e)
	} else if same {
		checks.looked(c.id, stamp, start, f)
	} else {
		checks.rejectStamp(c.id, now, f)
	}
	return d.verifyPicture(ctx, checks, podcast, f, c)
}

// verifyPicture confirms the bytes of a picture of a chapter, or gives it up. A
// feed is made again if another request is just reading the file. A request of
// the chapters alone reads it itself then, because nobody tries again.
func (d *rssDelivery) verifyPicture(ctx context.Context, checks *feedChecks, podcast string, f *intentFile, c companionFileClaim) error {
	verify := d.verify
	if checks == nil {
		verify = d.verifyAlone
	}
	e := d.settled(f, verify(ctx, f, c.hash))
	if !errors.Is(e, errFileChanged) {
		d.rejectUnverified(verificationClassCompanion, podcast, c.id, c.hash, c.size, f.change.found(), e)
	}
	return e
}

// verifyAlone is verify for a caller that does not wait while another one reads
// the same extra.
func (d *rssDelivery) verifyAlone(ctx context.Context, f *intentFile, expected string) error {
	e := d.verify(ctx, f, expected)
	if !errors.Is(e, errRSSVerificationIncomplete) || !d.currentChange(f) {
		return e
	}
	// verify has already looked at the state of the file.
	hash, e := digestIntentFileBounded(ctx, f, maxRetainedCompanionBytes)
	switch {
	case e == nil && !d.currentChange(f):
		return errRSSVerificationIncomplete
	case e == nil && hash != expected:
		return errRSSDigestMismatch // also if time is up now
	case ctx.Err() != nil:
		return ctx.Err()
	case e != nil:
		return errInspectionUncertain
	}
	return nil
}

func (d *rssDelivery) keepExactPicture(ctx context.Context, checks *feedChecks, podcast string, c companionFileClaim, f *intentFile) error {
	var s unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &s) != nil {
		return d.settled(f, errInspectionUncertain)
	}
	// This reads the file again if it is no longer as it was when it was exact.
	e := d.verifyPicture(ctx, checks, podcast, f, c)
	if e == nil {
		checks.keepPicture(c.id, c.hash, fileStamp(s), f)
	}
	return e
}

func (v *feedChecks) keepPicture(id, hash, stamp string, f *intentFile) {
	if v == nil || stamp == "" {
		return
	}
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	if v.stamp(id, hash, pictureFacts) != stamp {
		v.accept(id, fileResult{hash: hash, facts: pictureFacts, stamp: stamp}, f)
	}
}

// keepText keeps the result for a transcript or chapter document.
func (v *feedChecks) keepText(id, hash, facts, stamp string, compared *comparedText, f *intentFile) {
	if v == nil || facts == "" || stamp == "" {
		return
	}
	packed := compared.pack("")
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	v.accept(id, fileResult{hash: hash, facts: facts, stamp: stamp, private: true, compared: packed}, f)
}

// keepRecording keeps the result for a recording. The caller holds d.mu.
func (v *feedChecks) keepRecording(item rssFile, compared []byte, f *intentFile) {
	v.accept(item.id, fileResult{hash: item.hash, facts: recordingFacts(item), private: true, compared: compared}, f)
}

// withResultsOf hands the results on to work that outlives its request.
func withResultsOf(work, ctx context.Context) context.Context {
	for _, key := range []any{pictureResultsKey{}, feedChecksKey{}} {
		work = context.WithValue(work, key, ctx.Value(key))
	}
	return work
}

// deleteDeliveryChecks forgets the results of every podcast when private RSS is
// turned off as a whole. Turning it off for one podcast deletes its rows.
func deleteDeliveryChecks(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM delivery_checks`)
	return e
}
