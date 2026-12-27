package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Decoding a picture completely takes far longer than everything else that is
// checked before a file is delivered, and a feed needs that for every picture
// in every episode. The result depends on nothing but the picture's bytes, so
// it is kept with their digest: for the running program here, and in the
// catalogue for the next start. The size limits, the search for private values
// and the check of the picture's metadata are repeated every time.
//
// Raise the revision when a picture decoder or a limit of servable changes;
// results of another revision are ignored and replaced.
const pictureRules = 1

const (
	// Digests held in memory for all podcasts together. The podcast in use is
	// always held completely.
	maxPictureResults = 200_000
	pictureFlushCount = 256
	pictureFlushDelay = 2 * time.Second
)

type pictureUse uint8

const (
	pictureWhole    pictureUse = iota // decodes completely
	pictureServable                   // a copy for podcast apps can be made
	pictureUses
)

type pictureResult [pictureUses]sql.NullBool

type pictureResults struct {
	podcast string
	c       *catalogue
	mu      sync.Mutex
	known   map[string]pictureResult
	pending map[string]bool
	since   time.Time // of the first pending result
}

// pictureArchive holds the results of the podcasts used last.
type pictureArchive struct {
	mu       sync.Mutex
	podcasts map[string]*pictureResults
}

type pictureResultsKey struct{}

// withPictureResults offers what is known about the podcast's pictures to the
// inspectors. The caller has them store what they add when it is done, see
// storePictureResults. Without the catalogue everything is examined again.
func (r *archiveRoots) withPictureResults(ctx context.Context, podcast string) context.Context {
	v := r.pictures.get(podcast)
	if v == nil {
		var e error
		if v, e = loadPictureResults(ctx, r.catalogue, podcast); e != nil {
			return ctx
		}
		v = r.pictures.put(podcast, v)
	}
	return context.WithValue(ctx, pictureResultsKey{}, v)
}

// samePictureResults hands them on to work that outlives its request.
func samePictureResults(work, ctx context.Context) context.Context {
	return context.WithValue(work, pictureResultsKey{}, ctx.Value(pictureResultsKey{}))
}

// storePictureResults stores what was found out, unless all is false and so
// little is new that it can wait. The caller has no transaction open.
func storePictureResults(ctx context.Context, all bool) {
	pictureResultsOf(ctx).store(ctx, all)
}

func pictureResultsOf(ctx context.Context) *pictureResults {
	v, _ := ctx.Value(pictureResultsKey{}).(*pictureResults)
	return v
}

func (v *pictureResults) due(all bool) bool {
	if v == nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.pending) > 0 && (all || len(v.pending) >= pictureFlushCount || time.Since(v.since) >= pictureFlushDelay)
}

func (p *pictureArchive) get(podcast string) *pictureResults {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.podcasts[podcast]
}

func (p *pictureArchive) put(podcast string, v *pictureResults) *pictureResults {
	p.mu.Lock()
	defer p.mu.Unlock()
	if old := p.podcasts[podcast]; old != nil {
		return old
	}
	total := len(v.known)
	for id, old := range p.podcasts {
		old.mu.Lock()
		n, busy := len(old.known), len(old.pending) > 0
		old.mu.Unlock()
		if total+n > maxPictureResults && !busy {
			delete(p.podcasts, id)
			continue
		}
		total += n
	}
	if p.podcasts == nil {
		p.podcasts = map[string]*pictureResults{}
	}
	p.podcasts[podcast] = v
	return v
}

func loadPictureResults(ctx context.Context, c *catalogue, podcast string) (*pictureResults, error) {
	v := &pictureResults{podcast: podcast, c: c, known: map[string]pictureResult{}, pending: map[string]bool{}}
	return v, c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT sha256,whole,servable FROM picture_checks WHERE podcast_id=? AND rules=?`, podcast, pictureRules)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var hash string
			var result pictureResult
			if e = rows.Scan(&hash, &result[pictureWhole], &result[pictureServable]); e != nil {
				return e
			}
			v.known[hash] = result
		}
		return rows.Err()
	})
}

func (v *pictureResults) store(ctx context.Context, all bool) {
	if !v.due(all) {
		return
	}
	v.mu.Lock()
	batch := make(map[string]pictureResult, len(v.pending))
	for hash := range v.pending {
		batch[hash] = v.known[hash]
	}
	clear(v.pending)
	v.mu.Unlock()
	// The work these results come from may have been cancelled meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	e := v.c.write(ctx, func(tx *sql.Tx) error {
		stmt, e := tx.PrepareContext(ctx, `INSERT INTO picture_checks(podcast_id,sha256,rules,whole,servable) SELECT podcast_id,?2,?3,?4,?5 FROM podcasts WHERE podcast_id=?1 ON CONFLICT(podcast_id,sha256) DO UPDATE SET rules=excluded.rules,whole=excluded.whole,servable=excluded.servable`)
		if e != nil {
			return e
		}
		defer stmt.Close()
		for hash, result := range batch {
			if _, e = stmt.ExecContext(ctx, v.podcast, hash, pictureRules, result[pictureWhole], result[pictureServable]); e != nil {
				return e
			}
		}
		return nil
	})
	if e == nil {
		return
	}
	if !errors.Is(e, errWriterBusy) {
		slog.Warn("picture check results not stored", "reason", failureReason(e))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for hash := range batch {
		v.note(hash)
	}
}

// note marks a result for storing. The caller holds mu.
func (v *pictureResults) note(hash string) {
	if len(v.pending) == 0 {
		v.since = time.Now()
	}
	v.pending[hash] = true
}

// checkPicture returns what examine finds out about the bytes with this
// digest. Only examine's nil and its unfit error are results about them; any
// other error, for example of a cancelled request, is no result.
func checkPicture(ctx context.Context, use pictureUse, hash string, unfit error, examine func() error) error {
	v, _ := ctx.Value(pictureResultsKey{}).(*pictureResults)
	if v == nil {
		return examine()
	}
	v.mu.Lock()
	known := v.known[hash][use]
	v.mu.Unlock()
	if e := ctx.Err(); e != nil {
		return e
	}
	if known.Valid {
		if known.Bool {
			return nil
		}
		return unfit
	}
	e := examine()
	if e != nil && e != unfit || ctx.Err() != nil {
		return e
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	result := v.known[hash]
	result[use] = sql.NullBool{Bool: e == nil, Valid: true}
	v.known[hash] = result
	v.note(hash)
	return e
}

// knownPicture reports whether the bytes with this digest are known to be fit.
func knownPicture(ctx context.Context, use pictureUse, hash string) bool {
	v, _ := ctx.Value(pictureResultsKey{}).(*pictureResults)
	if v == nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	known := v.known[hash][use]
	return known.Valid && known.Bool
}
