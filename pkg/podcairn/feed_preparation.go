package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// The first complete feed of a large archive can take minutes, far longer than
// an app waits. PodCairn therefore does the same checks in the background: at
// the start, when private RSS is turned on, after an app has given up, and when
// episodes have arrived that nobody has asked for yet. This also looks at the
// files that a feed listed as they were seen last, see feedChecks.
//
// It works in short steps and holds the podcast only during one, so that
// downloads, integrity checks and changes by the operator get their turn; they
// also end a running step. After each step it rests at least as long as the
// step took, and it waits while an app is loading a feed.
const (
	preparationStep     = time.Second // of work; one file can take longer
	preparationInterval = 5 * time.Minute
	preparationPasses   = 3 // in a row, if results are deleted meanwhile
	preparationTries    = 5
)

var errPrivateRSSOff = errors.New("private RSS is off")

type unchecked struct {
	episodes, extras int
	deleted          uint64 // see resultStore.deletions; with another number this no longer holds
}

type feedPreparation struct {
	mu      sync.Mutex
	started bool
	queue   []string
	all     bool // look for podcasts that have something new
	looking bool // that is going on
	wake    chan struct{}
	// Podcasts whose files were all looked at since the start, with the number
	// of files that have no stored result nevertheless, for example because
	// they hold something private.
	finished map[string]unchecked
	current  string
	// Podcasts with files whose check gave no result. They are tried again less
	// and less often, unless something else is new.
	unfinished map[string]unchecked
	pauses     recheckPauses
}

// startPreparing begins the background work, which ends with the service.
// busy reports that a download or check is using the disk.
func (d *rssDelivery) startPreparing(busy func() bool) {
	p := &d.preparation
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopping || p.started {
		return
	}
	p.mu.Lock()
	p.started, p.wake, p.finished, p.unfinished = true, make(chan struct{}, 1), map[string]unchecked{}, map[string]unchecked{}
	p.mu.Unlock()
	d.proofDone.Go(func() {
		defer d.roots.catalogue.stopOnFault("feed preparation")
		d.prepareAll()
		tick := time.NewTicker(preparationInterval)
		defer tick.Stop()
		for d.ctx.Err() == nil {
			select {
			case <-tick.C:
				d.prepareSoon() // also between two podcasts
			default:
			}
			podcast, all := p.next()
			if all {
				d.prepareAll()
				continue
			}
			if podcast != "" {
				d.preparePodcast(podcast, busy)
				continue
			}
			select {
			case <-d.ctx.Done():
			case <-p.wake:
			case <-tick.C:
				d.prepareAll()
			}
		}
	})
}

// prepareSoon queues every podcast that has something new, without waiting for
// the catalogue.
func (d *rssDelivery) prepareSoon() {
	p := &d.preparation
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		return
	}
	p.all = true
	p.notify()
}

// prepare queues a podcast.
func (d *rssDelivery) prepare(podcast string) {
	p := &d.preparation
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started || p.current == podcast || slices.Contains(p.queue, podcast) {
		return
	}
	delete(p.finished, podcast)
	p.queue = append(p.queue, podcast)
	p.notify()
}

func (p *feedPreparation) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// next returns what to prepare, or that all podcasts are to be looked at first.
func (p *feedPreparation) next() (podcast string, all bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current, p.looking, p.all = "", p.all, false
	if !p.looking && len(p.queue) > 0 {
		p.current, p.queue = p.queue[0], p.queue[1:]
	}
	return p.current, p.looking
}

// prepareAll queues every podcast with private RSS that has something new.
func (d *rssDelivery) prepareAll() {
	var ids []string
	e := d.roots.catalogue.read(d.ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(d.ctx, `SELECT podcast_id FROM rss_podcasts WHERE EXISTS(SELECT 1 FROM rss_global) ORDER BY podcast_id`)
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
	})
	if e != nil {
		return
	}
	// Podcasts without private RSS, or deleted ones, need no note any more.
	p := &d.preparation
	p.mu.Lock()
	for _, noted := range []map[string]unchecked{p.finished, p.unfinished} {
		maps.DeleteFunc(noted, func(id string, _ unchecked) bool { _, found := slices.BinarySearch(ids, id); return !found })
	}
	p.mu.Unlock()
	for _, id := range ids {
		if v, e := d.feedReadiness(d.ctx, id); e == nil && (!v.looked || !v.Ready()) && !p.rests(id, v) {
			d.prepare(id)
		}
	}
}

// feedReadiness tells how far the checks for the feed of a podcast are. Extras
// are the files of its pictures, chapters and transcripts.
type feedReadiness struct {
	Episodes, Checked     int
	Extras, CheckedExtras int
	looked                bool // all files were looked at since the start
	working               bool // they are being looked at, or are next in line
	left                  unchecked
}

// Ready reports that every file has a result, so that an app gets the feed
// without waiting for files, except for what Rechecking says.
func (v feedReadiness) Ready() bool {
	done := func(missing, left int) bool { return missing <= 0 || v.looked && missing <= left }
	return done(v.Episodes-v.Checked, v.left.episodes) && done(v.Extras-v.CheckedExtras, v.left.extras)
}

// Rechecking reports that the results come from before the start or an earlier
// pass, and the files are still to be looked at again. A result that no longer
// fits then makes the feed read its file.
func (v feedReadiness) Rechecking() bool { return v.Ready() && !v.looked }

// Working reports that this is going on. It is not after a pass that did not
// reach every file, until the next attempt.
func (v feedReadiness) Working() bool { return v.working }

func (d *rssDelivery) feedReadiness(ctx context.Context, podcast string) (v feedReadiness, e error) {
	var deletions uint64
	e = d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		// A result that is still to be deleted is of no use to a feed.
		files, all, number := d.roots.results.deletions(podcast)
		deletions = number
		deleted, e := json.Marshal(append([]string{}, files...))
		if e != nil {
			return e
		}
		usable := ` AND NOT ?2 AND c.object_id NOT IN (SELECT value FROM json_each(?3))`
		if d.roots.results.unreadLeft() {
			usable += ` AND c.rowid NOT IN (` + unreadRowsSQL + `)`
		}
		if e := q.QueryRowContext(ctx, `SELECT count(*),count(c.object_id) FROM companion_assets a LEFT JOIN delivery_checks c ON c.podcast_id=a.podcast_id AND c.object_id=a.asset_id AND c.sha256=a.sha256 AND c.rules=?1`+usable+` WHERE a.podcast_id=?4 AND a.state='retained' AND a.storage_kind='file' AND a.kind IN ('`+artworkKind+`','`+chaptersKind+`','`+transcriptKind+`','`+chapterArtKind+`','`+noteImageKind+`') AND EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=a.asset_id) AND `+deliverableCompanionSQL("a")+` AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND `+rssEpisodeSQL+`))`, deliveryRules, all, string(deleted), podcast).Scan(&v.Extras, &v.CheckedExtras); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT count(*),count(c.object_id) FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' LEFT JOIN delivery_checks c ON c.podcast_id=e.podcast_id AND c.object_id=e.episode_id AND c.sha256=e.final_sha256 AND c.rules=?1`+usable+` WHERE e.podcast_id=?4 AND `+rssEpisodeSQL, deliveryRules, all, string(deleted), podcast).Scan(&v.Episodes, &v.Checked)
	})
	p := &d.preparation
	p.mu.Lock()
	defer p.mu.Unlock()
	if left, ok := p.finished[podcast]; ok && left.deleted == deletions {
		v.left, v.looked = left, true
	}
	v.left.deleted = deletions
	v.working = p.all || p.looking || p.current == podcast || slices.Contains(p.queue, podcast)
	return v, e
}

func (d *rssDelivery) preparePodcast(podcast string, busy func() bool) {
	step := preparationCursor{podcast: podcast}
	d.roots.results.dropGone(d.ctx, d.roots.catalogue, podcast)
	before, e := d.feedReadiness(d.ctx, podcast)
	if e != nil {
		return
	}
	for tries, passes := 0, 1; ; {
		// An app that is loading a feed does the same work itself.
		for len(d.feeds) > 0 {
			if !rssPause(d.ctx, 250*time.Millisecond) {
				return
			}
		}
		start := time.Now()
		e := d.prepareStep(&step)
		// The page reads the state of the preparation from the catalogue.
		if saved := d.roots.results.finish(d.ctx); e == nil && !saved {
			e = errWriterBusy
		}
		rest := max(time.Since(start), 20*time.Millisecond)
		switch {
		case d.ctx.Err() != nil:
			return
		case errors.Is(e, errPrivateRSSOff):
			return
		case e != nil:
			if tries++; tries == preparationTries && !step.passOver {
				step.passOver, tries = true, 0
			} else if tries == preparationTries {
				slog.Info("private feed not prepared", "podcast", publicID(podcast), "reason", failureReason(e), "action", "none; PodCairn tries again later")
				return
			}
			rest = max(rest, time.Duration(tries)*time.Second)
		case step.done && step.missed:
			if d.limiter.logDue(podcast+"/preparation", 24*time.Hour) {
				slog.Info("private feed not prepared", "podcast", publicID(podcast), "reason", failureReason(errRSSProofIncomplete), "action", "none; PodCairn tries again later")
			}
			if v, e := d.feedReadiness(d.ctx, podcast); e == nil {
				d.preparation.rest(podcast, v)
			}
			return
		case step.done:
			// What was deleted meanwhile may belong to a file that this pass
			// had already looked at.
			after, e := d.feedReadiness(d.ctx, podcast)
			if e != nil {
				return
			}
			if after.left.deleted == before.left.deleted || passes == preparationPasses {
				d.finishPreparation(podcast, before, after)
				return
			}
			passes++
			step, before, tries = preparationCursor{podcast: podcast}, after, 0
		default:
			tries = 0
		}
		if len(d.streams) > 0 || busy != nil && busy() {
			rest *= 4
		}
		if !rssPause(d.ctx, rest) {
			return
		}
	}
}

// finishPreparation notes the end of a pass.
func (d *rssDelivery) finishPreparation(podcast string, before, v feedReadiness) {
	if v.Episodes != before.Episodes || v.Extras != before.Extras {
		return // the pass may have missed what arrived meanwhile; the next one won't
	}
	p := &d.preparation
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished[podcast] = v.missing()
	delete(p.unfinished, podcast)
	p.pauses.end(verificationKey{id: podcast})
}

func (v feedReadiness) missing() unchecked {
	return unchecked{v.Episodes - v.Checked, v.Extras - v.CheckedExtras, v.left.deleted}
}

// rest notes a pass in which a check gave no result.
func (p *feedPreparation) rest(podcast string, v feedReadiness) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unfinished != nil {
		p.unfinished[podcast] = v.missing()
		p.pauses.add(verificationKey{id: podcast}, time.Now())
	}
}

// rests reports whether to wait after such a pass, as nothing is new since.
func (p *feedPreparation) rests(podcast string, v feedReadiness) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.unfinished[podcast]
	return ok && last == v.missing() && p.pauses.waits(verificationKey{id: podcast}, time.Now())
}

type preparationCursor struct {
	podcast string
	show    bool // the podcast's own notes and pictures are done
	after   uint32
	done    bool

	picture  string // the last picture of a chapter that was looked at
	pictures bool   // all of them are done

	// After several failures, what has no result is passed over, so that it
	// doesn't keep the rest from being prepared.
	passOver, missed bool
}

// pass reports whether to go on after this failure.
func (c *preparationCursor) pass(ctx context.Context) bool {
	if !c.passOver || ctx.Err() != nil {
		return false
	}
	c.missed = true
	return true
}

type leftOutNowKey struct{}

// leftOutNow notes that a feed lacks something only because its check ended
// without a result. The podcast is then not completely looked at.
func leftOutNow(ctx context.Context) {
	if v, ok := ctx.Value(leftOutNowKey{}).(*atomic.Bool); ok {
		v.Store(true)
	}
}

// prepareStep does what assembleFeed does for the next few episodes, without a
// feed. What it finds out is kept like the results of a request.
func (d *rssDelivery) prepareStep(cursor *preparationCursor) (result error) {
	defer contained("feed preparation", errRSSProofIncomplete, &result)
	checking("feed preparation")
	podcast := cursor.podcast
	ctx, cancel := context.WithCancel(context.WithValue(d.ctx, rssLongContextKey{}, true))
	defer cancel()
	unlock, ok := sharePodcastInBackground(ctx, podcast, cancel)
	if !ok {
		return errWriterBusy
	}
	defer func() {
		if ctx.Err() != nil && result != nil {
			result = errWriterBusy // somebody needs the podcast
		}
		unlock()
	}()
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	var unfinished atomic.Bool
	ctx = context.WithValue(ctx, leftOutNowKey{}, &unfinished)
	defer func() { cursor.missed = cursor.missed || unfinished.Load() }()
	var folder string
	var meta PodcastMeta
	if e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		var on bool
		e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=? AND `+rssPublishedSQL+`1)`, podcast).Scan(&on)
		if e == nil && !on {
			return errPrivateRSSOff
		}
		if e = errors.Join(e, q.QueryRowContext(ctx, `SELECT p.folder_name FROM podcasts p WHERE p.podcast_id=? AND `+rssScopeSQL, podcast).Scan(&folder)); errors.Is(e, sql.ErrNoRows) {
			return errWriterBusy // for now
		}
		if e != nil {
			return e
		}
		if meta, e = catalogueMeta(ctx, q, podcast); e != nil {
			return e
		}
		return d.roots.catalogue.classify(ctx, q, podcast, &meta)
	}); e != nil {
		return e
	}
	dir, e := d.roots.openMediaDirectory(folder)
	if e != nil {
		return e
	}
	defer dir.Close()
	if e = checkFolderName(ctx, d.roots.media, folder); e != nil {
		return e
	}
	private := &privateOriginals{}
	defer private.close()
	contextKey := archiveProofContext(&meta)
	ctx, _ = d.withFeedChecks(ctx, podcast, &meta, contextKey, time.Duration(1<<62))
	base := d.origin + "/archive/" + podcast
	if !cursor.show {
		if _, _, _, e = d.showArtwork(ctx, podcast, base, &meta, contextKey); e != nil && !cursor.pass(ctx) {
			return e
		}
		if _, e = d.supplements(ctx, podcast, base, []string{""}, &meta, contextKey); e != nil && !cursor.pass(ctx) {
			return e
		}
		cursor.show = true
	}
	files, e := d.rssFilePage(ctx, podcast, folder, &meta, contextKey, cursor.after)
	if e != nil {
		return e
	}
	if len(files) == 0 {
		if e = d.remainingChapterPictures(ctx, cursor); e != nil && !cursor.pass(ctx) {
			return e
		}
		cursor.done = e != nil || cursor.pictures
		return nil
	}
	after := cursor.after
	batch := make([]rssFile, 0, len(files))
	for start := time.Now(); len(files) > 0 && (after == cursor.after || time.Since(start) < preparationStep); files = files[1:] {
		item, dir, mode := files[0], dir, d.roots.permissions.fileMode(false)
		if item.copy != nil {
			if e = private.open(ctx, d, podcast); e != nil {
				if d.rejectUnopened(verificationClassAudio, podcast, item, private.listed, e) {
					after = item.ordinal
					continue
				}
				if cursor.pass(ctx) {
					after = item.ordinal
					continue
				}
				return e
			}
			dir, mode = private.dir, privateFileMode
		}
		allowed, reason := d.episodeAllowed(ctx, podcast, dir, item, mode)
		if reason != "" && !cursor.pass(ctx) {
			return errRSSProofIncomplete
		}
		if allowed && cursor.passOver { // each by itself
			if e = d.encodeRSSBatch(ctx, xml.NewEncoder(io.Discard), podcast, base, []rssFile{item}, &meta, contextKey); e != nil && !cursor.pass(ctx) {
				return e
			}
			allowed = false
		}
		after = item.ordinal
		if allowed {
			batch = append(batch, item)
		}
	}
	if e = d.encodeRSSBatch(ctx, xml.NewEncoder(io.Discard), podcast, base, batch, &meta, contextKey); e != nil {
		return e
	}
	cursor.after = after
	return nil
}

// remainingChapterPictures looks at the pictures of chapters. The check of a
// chapter file reaches them only as long as that file has no result itself. One
// that is damaged counts too, because an older version may take its place.
func (d *rssDelivery) remainingChapterPictures(ctx context.Context, cursor *preparationCursor) error {
	type picture struct{ id, parent, key string }
	var list []picture
	if e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT a.asset_id,d.parent_id,d.recognition_key FROM companion_assets a JOIN companion_declarations d ON d.current_id=a.asset_id WHERE a.podcast_id=? AND a.kind='`+chapterArtKind+`' AND a.state='retained' AND a.storage_kind='file' AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND `+rssEpisodeSQL+`)) AND a.asset_id>? ORDER BY a.asset_id LIMIT 256`, cursor.podcast, cursor.picture)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v picture
			if e = rows.Scan(&v.id, &v.parent, &v.key); e != nil {
				return e
			}
			list = append(list, v)
		}
		return rows.Err()
	}); e != nil {
		return e
	}
	start := time.Now()
	for i, v := range list {
		if i > 0 && time.Since(start) >= preparationStep {
			return nil
		}
		if _, e := d.qualifiedChapterArtwork(ctx, cursor.podcast, v.parent, v.key); unseen(e) {
			leftOutNow(ctx)
		} else if e != nil && !refused(e) {
			return e
		}
		cursor.picture = v.id
	}
	cursor.pictures = len(list) == 0
	return nil
}
