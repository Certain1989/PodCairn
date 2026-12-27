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
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"slices"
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
	// The texts of one file; a file with more is read again each time.
	maxComparedText = 1 << 20
	// Results held in memory for all podcasts together. The podcast in use is
	// always held completely.
	maxDeliveryChecks  = 200_000
	deliveryFlushCount = 256
	deliveryFlushBytes = 8 << 20
	deliveryFlushDelay = 2 * time.Second
	deliveryRowPage    = 64
	deliverySettle     = time.Second // to store the rest at the end, and one write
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

type deliveryCheck struct {
	hash, facts, stamp string
	private            bool            // depends on what is private
	context            string          // what was private when it was compared last
	change             *rssChangeToken // the file as it was looked at last by this process
}

type deliveryRow struct {
	hash, facts, stamp string
	compared           []byte
}

// deliveryActivation is what private RSS was turned on with, for all podcasts and
// for one. Results belong to it and end with it.
type deliveryActivation struct{ global, podcast string }

// deliveryChecks is what is known about the files of one podcast. There is one
// for each podcast until PodCairn stops, so everybody who drops a result drops
// it for all others. Its results can be unloaded at any time: a file without one
// is looked at again.
type deliveryChecks struct {
	podcast   string
	c         *catalogue
	comparing sync.Mutex // held while stored texts are compared
	// saving is held while results are read from the catalogue or written to it,
	// and by whoever unloads them or changes the activation. So what is read has
	// either been written before or still waits in pending.
	saving     chan struct{}
	mu         sync.Mutex
	activation deliveryActivation
	used       time.Time // by a feed or the preparation
	loaded     bool      // known holds all stored results
	loads      int       // counts how often they were loaded
	context    string    // what every result was compared with last
	known      map[string]*deliveryCheck
	pending    map[string]deliveryRow
	bytes      int
	since      time.Time // of the first pending result
}

// deliveryArchive holds the results of all podcasts.
type deliveryArchive struct {
	mu       sync.Mutex
	podcasts map[string]*deliveryChecks
}

func newDeliveryChecks(c *catalogue, podcast string) *deliveryChecks {
	return &deliveryChecks{podcast: podcast, c: c, saving: make(chan struct{}, 1), known: map[string]*deliveryCheck{}, pending: map[string]deliveryRow{}}
}

func (a *deliveryArchive) of(c *catalogue, podcast string) *deliveryChecks {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.podcasts[podcast]
	if v == nil {
		v = newDeliveryChecks(c, podcast)
		if a.podcasts == nil {
			a.podcasts = map[string]*deliveryChecks{}
		}
		a.podcasts[podcast] = v
	}
	return v
}

func (a *deliveryArchive) all() (out []*deliveryChecks) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, v := range a.podcasts {
		out = append(out, v)
	}
	return out
}

// makeRoom unloads the results that were not used for the longest time if there
// are too many, except those of the podcast used last.
func (a *deliveryArchive) makeRoom() {
	type held struct {
		v     *deliveryChecks
		count int
		used  time.Time
	}
	var list []held
	total := 0
	for _, v := range a.all() {
		v.mu.Lock()
		n, at := len(v.known), v.used
		v.mu.Unlock()
		total += n
		list = append(list, held{v, n, at})
	}
	if total <= maxDeliveryChecks {
		return
	}
	slices.SortFunc(list, func(x, y held) int { return x.used.Compare(y.used) })
	for _, h := range list[:len(list)-1] {
		if total > maxDeliveryChecks && h.count > 0 && h.v.unload() {
			total -= h.count
		}
	}
}

// settle stores what is left of a time when the catalogue was busy. Later there
// is perhaps no feed that does it. Unless wait is set, it leaves out results
// that somebody is reading or storing.
func (a *deliveryArchive) settle(ctx context.Context, wait bool) {
	ctx, cancel := context.WithTimeout(ctx, deliverySettle)
	defer cancel()
	var busy []*deliveryChecks
	for _, v := range a.all() {
		if ctx.Err() != nil {
			return
		}
		if v.tryBegin() {
			v.write(ctx)
			v.end()
		} else if wait {
			busy = append(busy, v)
		}
	}
	for _, v := range busy {
		if !v.begin(ctx) {
			return
		}
		v.write(ctx)
		v.end()
	}
}

// begin waits for its turn with the stored results until ctx ends.
func (v *deliveryChecks) begin(ctx context.Context) bool {
	if v.tryBegin() {
		return true
	}
	select {
	case v.saving <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (v *deliveryChecks) tryBegin() bool {
	select {
	case v.saving <- struct{}{}:
		return true
	default:
		return false
	}
}

func (v *deliveryChecks) end() { <-v.saving }

// unload frees the memory, unless something is not stored yet.
func (v *deliveryChecks) unload() bool {
	if !v.tryBegin() {
		return false
	}
	defer v.end()
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.pending) > 0 {
		return false
	}
	v.known, v.context, v.loaded = map[string]*deliveryCheck{}, "", false
	return true
}

func (v *deliveryChecks) ready(now deliveryActivation) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.used = time.Now()
	return v.loaded && v.activation == now
}

func readDeliveryActivation(ctx context.Context, q *sql.Conn, podcast string) (now deliveryActivation, e error) {
	e = q.QueryRowContext(ctx, `SELECT g.activation_id,p.activation_id FROM rss_global g JOIN rss_podcasts p WHERE p.podcast_id=?`, podcast).Scan(&now.global, &now.podcast)
	return now, e
}

// load reads the stored results of the current activation, which it returns.
// What this process has found out since they were stored takes precedence.
func (v *deliveryChecks) load(ctx context.Context) (now deliveryActivation, e error) {
	if !v.begin(ctx) {
		return now, ctx.Err()
	}
	defer v.end()
	stored, current := map[string]*deliveryCheck{}, false
	if e = v.c.read(ctx, func(q *sql.Conn) error {
		// Read in here, so that an earlier activation never follows a later one.
		var e error
		if now, e = readDeliveryActivation(ctx, q, v.podcast); e != nil {
			return e
		}
		if current = v.ready(now); current {
			return nil
		}
		rows, e := q.QueryContext(ctx, `SELECT object_id,sha256,facts,stamp,compared IS NOT NULL FROM delivery_checks WHERE podcast_id=?1 AND rules=?2`, v.podcast, deliveryRules)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var c deliveryCheck
			if e = rows.Scan(&id, &c.hash, &c.facts, &c.stamp, &c.private); e != nil {
				return e
			}
			stored[id] = &c
		}
		return rows.Err()
	}); e != nil || current {
		return now, e
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.activation != now {
		v.known, v.pending, v.bytes = map[string]*deliveryCheck{}, map[string]deliveryRow{}, 0
	}
	for id, c := range stored {
		_, waiting := v.pending[id]
		if v.known[id] == nil && !waiting {
			v.known[id] = c
		}
	}
	// The stored ones are still to be compared with what is private now.
	v.activation, v.context, v.loaded = now, "", true
	v.loads++
	return now, nil
}

// feedChecks is the use of those results for one feed, which is built with one
// state of what is private. A nil value knows nothing.
type feedChecks struct {
	*deliveryChecks
	d       *rssDelivery
	began   deliveryActivation // with another one, nothing is used or added
	context string
	look    time.Duration // left for looking at files whose result is stored
	unseen  bool          // a file was listed without looking at it
	overlap int           // see disclosureOverlap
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
	if meta.MetadataContextRestricted || !meta.metadataClassified {
		return ctx, nil
	}
	v, began, e := d.deliveryChecks(ctx, podcast)
	if e != nil || v.compare(ctx, meta, contextKey) != nil {
		return ctx, nil
	}
	checks := &feedChecks{deliveryChecks: v, d: d, began: began, context: contextKey, look: look, overlap: disclosureOverlap(meta)}
	return context.WithValue(ctx, feedChecksKey{}, checks), checks
}

// deliveryChecks returns the results of a podcast and what they belong to.
func (d *rssDelivery) deliveryChecks(ctx context.Context, podcast string) (*deliveryChecks, deliveryActivation, error) {
	c := d.roots.catalogue
	var now deliveryActivation
	if e := c.read(ctx, func(q *sql.Conn) (e error) {
		now, e = readDeliveryActivation(ctx, q, podcast)
		return e
	}); e != nil {
		return nil, now, e
	}
	v := d.checks.of(c, podcast)
	if !v.ready(now) {
		var e error
		if now, e = v.load(ctx); e != nil {
			return nil, now, e
		}
	}
	d.checks.makeRoom() // also if they are loaded, because they grow
	return v, now, nil
}

// compare repeats every stored comparison if something else is private now. A
// result that does not pass keeps its earlier context, so its file is read.
func (v *deliveryChecks) compare(ctx context.Context, meta *PodcastMeta, contextKey string) error {
	v.comparing.Lock()
	defer v.comparing.Unlock()
	v.mu.Lock()
	same, loads := v.context == contextKey, v.loads
	waiting := make(map[string]deliveryRow, len(v.pending))
	for id, row := range v.pending {
		waiting[id] = row
	}
	v.mu.Unlock()
	if same {
		return nil
	}
	check := func(id string, row deliveryRow) {
		if row.compared == nil || !stillPublic(ctx, meta, row.compared) {
			return
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		if c := v.known[id]; c != nil && c.hash == row.hash && c.facts == row.facts {
			c.context = contextKey
		}
	}
	type storedRow struct {
		id string
		deliveryRow
	}
	for after := ""; ; {
		var page []storedRow
		e := v.c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT object_id,sha256,facts,compared FROM delivery_checks WHERE podcast_id=? AND rules=? AND object_id>? AND compared IS NOT NULL ORDER BY object_id LIMIT ?`, v.podcast, deliveryRules, after, deliveryRowPage)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r storedRow
				if e = rows.Scan(&r.id, &r.hash, &r.facts, &r.compared); e != nil {
					return e
				}
				page = append(page, r)
			}
			return rows.Err()
		})
		if e != nil {
			return e
		}
		for _, r := range page {
			if _, newer := waiting[r.id]; !newer {
				check(r.id, r.deliveryRow)
			}
		}
		if len(page) < deliveryRowPage {
			break
		}
		after = page[len(page)-1].id
	}
	for id, row := range waiting {
		check(id, row)
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.loaded && v.loads == loads {
		v.context = contextKey
	}
	return nil
}

// recordingFacts names everything besides the bytes and what is private that
// the inspection of a recording depends on. With strict metadata it refuses
// whatever it does not interpret, private or not.
func recordingFacts(f rssFile) string {
	m := f.proofMeta
	return catalogueDigest(fmt.Appendf(nil, "recording\x00%t\x00%t\x00%t\x00%s\x00%s\x00%s\x00%v\x00%d\x00%d\x00%q", m.descriptiveMetadata, m.metadataClassified, m.MetadataHistoryUnknown, f.copyHash(), f.mime, filepath.Ext(f.reserved()), f.published.ms, f.published.subms, f.ordinal, f.guid))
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

// current returns the result for a file with these bytes and facts, if it holds
// for what is private now. The caller holds v.mu.
func (v *feedChecks) current(id, hash, facts string) *deliveryCheck {
	if c := v.known[id]; c != nil && v.activation == v.began && c.hash == hash && c.facts == facts && (!c.private || c.context == v.context) {
		return c
	}
	return nil
}

// find returns a copy, because another feed or the preparation can replace or
// drop the result at any time.
func (v *feedChecks) find(id, hash, facts string) (deliveryCheck, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.current(id, hash, facts); c != nil {
		return *c, true
	}
	return deliveryCheck{}, false
}

// covers reports whether a result for item can be used in this feed at all.
func (v *feedChecks) covers(item rssFile) bool {
	return v != nil && !item.restricted && item.proofMeta != nil && item.proofContext == v.context
}

// allows reports whether a recording with the bytes and circumstances of item
// passed its inspection and still does with what is private now.
func (v *feedChecks) allows(item rssFile) bool {
	if !v.covers(item) {
		return false
	}
	_, ok := v.find(item.id, item.hash, recordingFacts(item))
	return ok
}

// unopened reports whether an allowed recording can be listed without looking
// at its file. Its bytes were complete when the file had its recorded state.
func (v *feedChecks) unopened(item rssFile) bool {
	return v.covers(item) && v.look <= 0 && item.stamp != "" && v.skip(item.id, item.hash, recordingFacts(item), false)
}

// skip leaves out the look at a file that has a result, unless the file is
// known to have changed since the last one. It finds and uses the result in one
// step: once another reader has dropped it, nobody may still act on a copy.
func (v *feedChecks) skip(id, hash, facts string, stamped bool) bool {
	v.d.mu.Lock() // before v.mu, as in archiveProof
	defer v.d.mu.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	c := v.current(id, hash, facts)
	if c == nil || stamped && c.stamp == "" {
		return false
	}
	if c.change != nil && v.d.changes.valid(c.change) {
		return true
	}
	if c.change != nil && c.change.changed {
		return false
	}
	v.unseen = true
	return true
}

// looked takes the time for one opened file from what is left, and remembers
// the state in which it was seen.
func (v *feedChecks) looked(id string, start time.Time, f *intentFile) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.known[id]; c != nil && v.activation == v.began {
		v.look -= time.Since(start)
		if f != nil {
			c.change = f.change
		}
	}
}

// forget drops the result for a file that is missing or no longer in the state
// it was checked in, so that no feed lists it without another look. The stored
// result goes too, because results are read again after others took their place
// in memory. Until it is gone, the row in pending keeps it from being used.
func (v *feedChecks) forget(id string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.activation != v.began || v.loaded && v.known[id] == nil {
		return
	}
	delete(v.known, id)
	v.wait(id, deliveryRow{})
}

// extraStamp returns the state in which the file of an extra had its bytes, if
// these passed their check under the same circumstances.
func (v *feedChecks) extraStamp(id, hash, facts string) string {
	if v == nil || facts == "" {
		return ""
	}
	c, _ := v.find(id, hash, facts)
	return c.stamp
}

// unopenedExtra is unopened for a picture, transcript or chapter document.
func (v *feedChecks) unopenedExtra(ctx context.Context, id, hash, facts string) bool {
	if v == nil || v.look > 0 || facts == "" {
		return false
	}
	return (facts != pictureFacts || knownPicture(ctx, pictureServable, hash)) && v.skip(id, hash, facts, true)
}

func (v *feedChecks) keepPicture(id, hash, stamp string, f *intentFile) {
	if v != nil && stamp != "" && v.extraStamp(id, hash, pictureFacts) != stamp {
		v.keep(id, deliveryRow{hash: hash, facts: pictureFacts, stamp: stamp}, false, f)
	}
}

// openPicture, exactPicture and keepExactPicture are for the pictures of
// chapters. Outside of a feed their files are always read.
func (v *feedChecks) openPicture(dir *os.File, c companionFileClaim) (*intentFile, error) {
	if v == nil {
		return inspectIntentFile(dir, companionFilename(c.id))
	}
	change, e := v.d.watchName(dir, companionFilename(c.id))
	if e != nil {
		return nil, e
	}
	f, e := inspectIntentFile(dir, companionFilename(c.id))
	if f != nil {
		f.change = change
	}
	return f, e
}

func (v *feedChecks) exactPicture(ctx context.Context, f *intentFile, c companionFileClaim, start time.Time) (bool, error) {
	if v == nil {
		return exactCompanionFile(ctx, f, c.size, c.hash), nil
	}
	if f == nil || f.links != 1 || !privateRegular(f.file) || f.size != c.size {
		v.forget(c.id)
		return false, nil
	}
	if v.d.trustState(f, c.hash, v.extraStamp(c.id, c.hash, pictureFacts)) {
		v.looked(c.id, start, f)
	} else {
		v.forget(c.id)
	}
	e := v.d.verify(ctx, f, c.hash)
	return e == nil, e
}

func (v *feedChecks) keepExactPicture(ctx context.Context, c companionFileClaim, f *intentFile) error {
	if v == nil {
		return nil
	}
	var s unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &s) != nil {
		return errInspectionUncertain
	}
	// This reads the file again if it is no longer as it was when it was exact.
	e := v.d.verify(ctx, f, c.hash)
	if e == nil {
		v.keepPicture(c.id, c.hash, fileStamp(s), f)
	}
	return e
}

// keepText keeps the result for a transcript or chapter document like
// keepRecording does.
func (v *feedChecks) keepText(id, hash, facts, stamp string, compared *comparedText, f *intentFile) {
	if v != nil && facts != "" && stamp != "" {
		v.keep(id, deliveryRow{hash: hash, facts: facts, stamp: stamp, compared: compared.pack("")}, true, f)
	}
}

// keepRecording keeps a result without compared texts, which were too many,
// only in memory and only for what is private now.
func (v *feedChecks) keepRecording(item rssFile, compared []byte, f *intentFile) {
	v.keep(item.id, deliveryRow{hash: item.hash, facts: recordingFacts(item), compared: compared}, true, f)
}

// keep adds a positive result, which storeFileResults writes later.
func (v *feedChecks) keep(id string, row deliveryRow, private bool, f *intentFile) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.activation != v.began {
		return
	}
	v.known[id] = &deliveryCheck{hash: row.hash, facts: row.facts, stamp: row.stamp, private: private, context: v.context, change: f.change}
	if private && row.compared == nil {
		return
	}
	v.wait(id, row)
}

// wait adds a row to the ones to be stored. A row without a hash stands for a
// dropped result. The caller holds v.mu.
func (v *deliveryChecks) wait(id string, row deliveryRow) {
	if len(v.pending) == 0 {
		v.since = time.Now()
	}
	v.bytes += len(row.compared) - len(v.pending[id].compared)
	v.pending[id] = row
}

// store writes the pending results, unless all is false and they can wait. If
// ctx ends while others write, they stay pending.
func (v *deliveryChecks) store(ctx context.Context, all bool) {
	v.mu.Lock()
	later := len(v.pending) == 0 || !all && len(v.pending) < deliveryFlushCount && v.bytes < deliveryFlushBytes && time.Since(v.since) < deliveryFlushDelay
	v.mu.Unlock()
	if later || !v.tryBegin() && (!all || !v.begin(ctx)) {
		return
	}
	defer v.end()
	v.write(ctx)
}

// write stores the pending results between begin and end.
func (v *deliveryChecks) write(ctx context.Context) {
	v.mu.Lock()
	if len(v.pending) == 0 {
		v.mu.Unlock()
		return
	}
	batch, active := v.pending, v.activation
	v.pending, v.bytes = map[string]deliveryRow{}, 0
	v.mu.Unlock()
	// The work these results come from may have been cancelled meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	e := v.c.write(ctx, func(tx *sql.Tx) error {
		// Nothing is stored once private RSS was turned off.
		stmt, e := tx.PrepareContext(ctx, `INSERT INTO delivery_checks(podcast_id,object_id,sha256,rules,facts,stamp,compared) SELECT podcast_id,?4,?5,?6,?7,?8,?9 FROM rss_podcasts WHERE podcast_id=?1 AND activation_id=?2 AND EXISTS(SELECT 1 FROM rss_global WHERE activation_id=?3) ON CONFLICT(podcast_id,object_id) DO UPDATE SET sha256=excluded.sha256,rules=excluded.rules,facts=excluded.facts,stamp=excluded.stamp,compared=excluded.compared`)
		if e != nil {
			return e
		}
		defer stmt.Close()
		for id, row := range batch {
			if row.hash == "" {
				if _, e = tx.ExecContext(ctx, `DELETE FROM delivery_checks WHERE podcast_id=?1 AND object_id=?2 AND EXISTS(SELECT 1 FROM rss_podcasts WHERE podcast_id=?1 AND activation_id=?3) AND EXISTS(SELECT 1 FROM rss_global WHERE activation_id=?4)`, v.podcast, id, active.podcast, active.global); e != nil {
					return e
				}
				continue
			}
			if _, e = stmt.ExecContext(ctx, v.podcast, active.podcast, active.global, id, row.hash, deliveryRules, row.facts, row.stamp, row.compared); e != nil {
				return e
			}
		}
		return nil
	})
	if e == nil {
		return
	}
	if !errors.Is(e, errWriterBusy) {
		slog.Warn("feed check results not stored", "podcast", publicID(v.podcast), "reason", failureReason(e))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for id, row := range batch {
		if _, newer := v.pending[id]; !newer {
			v.wait(id, row)
		}
	}
}

// storeFileResults stores what the checks of files found out, unless all is
// false and so little is new that it can wait. The caller has no transaction
// open.
func storeFileResults(ctx context.Context, all bool) {
	storePictureResults(ctx, all)
	if v := feedChecksOf(ctx); v != nil {
		v.store(ctx, all)
	}
}

// sameFileResults hands them on to work that outlives its request.
func sameFileResults(work, ctx context.Context) context.Context {
	return context.WithValue(samePictureResults(work, ctx), feedChecksKey{}, ctx.Value(feedChecksKey{}))
}

// deleteDeliveryChecks forgets the results of every podcast when private RSS is
// turned off as a whole. Turning it off for one podcast deletes its rows.
func deleteDeliveryChecks(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM delivery_checks`)
	return e
}
