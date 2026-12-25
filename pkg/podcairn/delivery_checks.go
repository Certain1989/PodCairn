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
	"path/filepath"
	"sync"
	"time"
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

// pack returns the stored form: the lists as counted, length-prefixed bytes,
// compressed. The texts need not be valid UTF-8.
func (c *comparedText) pack(guid string) []byte {
	if c == nil || c.over {
		return nil
	}
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.DefaultCompression)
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

// deliveryChecks is what is known about the files of one podcast since private
// RSS was turned on for it.
type deliveryChecks struct {
	podcast, global, active string // the podcast and its activations
	c                       *catalogue
	comparing               sync.Mutex // held while stored texts are compared
	mu                      sync.Mutex
	context                 string // what every result was compared with last
	known                   map[string]*deliveryCheck
	pending                 map[string]deliveryRow
	bytes                   int
	since                   time.Time // of the first pending result
}

// deliveryArchive holds the results of the podcasts used last.
type deliveryArchive struct {
	mu       sync.Mutex
	podcasts map[string]*deliveryChecks
}

func (a *deliveryArchive) put(v *deliveryChecks) *deliveryChecks {
	a.mu.Lock()
	defer a.mu.Unlock()
	if old := a.podcasts[v.podcast]; old != nil && old.global == v.global && old.active == v.active {
		return old
	}
	total := len(v.known)
	for id, old := range a.podcasts {
		old.mu.Lock()
		n, busy := len(old.known), len(old.pending) > 0
		old.mu.Unlock()
		if total+n > maxDeliveryChecks && !busy {
			delete(a.podcasts, id)
			continue
		}
		total += n
	}
	if a.podcasts == nil {
		a.podcasts = map[string]*deliveryChecks{}
	}
	a.podcasts[v.podcast] = v
	return v
}

// feedChecks is the use of those results for one feed, which is built with one
// state of what is private. A nil value knows nothing.
type feedChecks struct {
	*deliveryChecks
	d       *rssDelivery
	context string
	look    time.Duration // left for looking at files whose result is stored
	unseen  bool          // a file was listed without looking at it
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
	v, e := d.deliveryChecks(ctx, podcast)
	if e != nil || v.compare(ctx, meta, contextKey) != nil {
		return ctx, nil
	}
	checks := &feedChecks{deliveryChecks: v, d: d, context: contextKey, look: look}
	return context.WithValue(ctx, feedChecksKey{}, checks), checks
}

func (d *rssDelivery) deliveryChecks(ctx context.Context, podcast string) (*deliveryChecks, error) {
	v := &deliveryChecks{podcast: podcast, c: d.roots.catalogue, known: map[string]*deliveryCheck{}, pending: map[string]deliveryRow{}}
	var old *deliveryChecks
	e := v.c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT g.activation_id,p.activation_id FROM rss_global g JOIN rss_podcasts p WHERE p.podcast_id=?`, podcast).Scan(&v.global, &v.active); e != nil {
			return e
		}
		d.checks.mu.Lock()
		old = d.checks.podcasts[podcast]
		d.checks.mu.Unlock()
		if old != nil && old.global == v.global && old.active == v.active {
			return nil
		}
		old = nil
		rows, e := q.QueryContext(ctx, `SELECT object_id,sha256,facts,stamp,compared IS NOT NULL FROM delivery_checks WHERE podcast_id=? AND rules=?`, podcast, deliveryRules)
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
			v.known[id] = &c
		}
		return rows.Err()
	})
	if e != nil {
		return nil, e
	}
	if old != nil {
		return old, nil
	}
	return d.checks.put(v), nil
}

// compare repeats every stored comparison if something else is private now. A
// result that does not pass keeps its earlier context, so its file is read.
func (v *deliveryChecks) compare(ctx context.Context, meta *PodcastMeta, contextKey string) error {
	v.comparing.Lock()
	defer v.comparing.Unlock()
	v.mu.Lock()
	same := v.context == contextKey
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
	v.context = contextKey
	v.mu.Unlock()
	return nil
}

// recordingFacts names everything besides the bytes and what is private that
// the inspection of a recording depends on. With strict metadata it refuses
// whatever it does not interpret, private or not.
func recordingFacts(f rssFile) string {
	m := f.proofMeta
	return catalogueDigest(fmt.Appendf(nil, "recording\x00%t\x00%t\x00%t\x00%s\x00%s\x00%s\x00%v\x00%d\x00%d\x00%q", m.descriptiveMetadata, m.metadataClassified, m.MetadataHistoryUnknown, f.copyHash(), f.mime, filepath.Ext(f.reserved()), f.published.ms, f.published.subms, f.ordinal, f.guid))
}

// The check of a picture depends on its bytes alone, see picture_checks.go.
// Its row says in which state the file had these bytes.
var pictureFacts = catalogueDigest([]byte("picture"))

func (v *feedChecks) find(id, hash, facts string) *deliveryCheck {
	if c := v.known[id]; c != nil && c.hash == hash && c.facts == facts && (!c.private || c.context == v.context) {
		return c
	}
	return nil
}

// allows reports whether a recording with the bytes and circumstances of item
// passed its inspection, and still does with what is private now.
func (v *feedChecks) allows(item rssFile) bool {
	if v == nil || item.restricted || item.proofMeta == nil || item.proofContext != v.context {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.find(item.id, item.hash, recordingFacts(item)) != nil
}

// unopened reports whether an allowed recording can be listed without looking
// at its file. Its bytes were complete when the file had its recorded state.
func (v *feedChecks) unopened(item rssFile) bool {
	return v != nil && v.look <= 0 && item.stamp != "" && v.allows(item) && v.skip(item.id)
}

func (v *feedChecks) skip(id string) bool {
	v.mu.Lock()
	change := v.known[id].change
	v.mu.Unlock()
	v.d.mu.Lock()
	defer v.d.mu.Unlock()
	if change == nil || !v.d.changes.valid(change) {
		v.unseen = true
	}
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
	if c := v.known[id]; c != nil {
		v.look -= time.Since(start)
		if f != nil {
			c.change = f.change
		}
	}
}

// pictureStamp returns the state in which a picture's file had its bytes.
func (v *feedChecks) pictureStamp(id, hash string) string {
	if v == nil {
		return ""
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.find(id, hash, pictureFacts); c != nil {
		return c.stamp
	}
	return ""
}

func (v *feedChecks) unopenedPicture(ctx context.Context, id, hash string) bool {
	return v != nil && v.look <= 0 && v.pictureStamp(id, hash) != "" && knownPicture(ctx, pictureServable, hash) && v.skip(id)
}

func (v *feedChecks) keepPicture(id, hash, stamp string, f *intentFile) {
	if v != nil && stamp != "" && v.pictureStamp(id, hash) != stamp {
		v.keep(id, deliveryRow{hash: hash, facts: pictureFacts, stamp: stamp}, false, f)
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
	v.known[id] = &deliveryCheck{hash: row.hash, facts: row.facts, stamp: row.stamp, private: private, context: v.context, change: f.change}
	if private && row.compared == nil {
		return
	}
	if len(v.pending) == 0 {
		v.since = time.Now()
	}
	v.bytes += len(row.compared)
	v.pending[id] = row
}

func (v *deliveryChecks) store(ctx context.Context, all bool) {
	v.mu.Lock()
	if len(v.pending) == 0 || !all && len(v.pending) < deliveryFlushCount && v.bytes < deliveryFlushBytes && time.Since(v.since) < deliveryFlushDelay {
		v.mu.Unlock()
		return
	}
	batch := v.pending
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
			if _, e = stmt.ExecContext(ctx, v.podcast, v.active, v.global, id, row.hash, deliveryRules, row.facts, row.stamp, row.compared); e != nil {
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
	if len(v.pending) == 0 {
		v.since = time.Now()
	}
	for id, row := range batch {
		if _, newer := v.pending[id]; !newer {
			v.bytes += len(row.compared)
			v.pending[id] = row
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
