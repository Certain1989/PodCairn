package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

// Decoding a picture completely takes far longer than everything else that is
// checked before a file is delivered, and a feed needs that for every picture
// in every episode. The result depends on nothing but the picture's bytes, so
// it is kept with their digest in the catalogue, see resultStore. The size
// limits, the search for private values and the check of the picture's metadata
// are repeated every time.
//
// Raise the revision when a picture decoder or a limit of servable changes;
// results of another revision are ignored and replaced.
const pictureRules = 2

type pictureUse uint8

const (
	pictureWhole    pictureUse = iota // decodes completely
	pictureServable                   // a copy for podcast apps can be made
	pictureUses
)

type pictureResult [pictureUses]sql.NullBool

// merge fills in what this result does not say.
func (r pictureResult) merge(other pictureResult) pictureResult {
	for use := range r {
		if !r[use].Valid {
			r[use] = other[use]
		}
	}
	return r
}

// pictureResults is what one piece of work knows about the podcast's pictures.
// A feed asks for most of them and reads all when it begins. Other work asks
// the catalogue for each picture.
type pictureResults struct {
	roots   *archiveRoots
	podcast string
	each    bool // known is not all that is stored
	mu      sync.Mutex
	known   map[string]pictureResult
}

type pictureResultsKey struct{}

// withPictureResults offers what is known about the podcast's pictures to the
// inspectors. The caller has no transaction open.
func (r *archiveRoots) withPictureResults(ctx context.Context, podcast string) context.Context {
	if v := pictureResultsOf(ctx); v != nil && v.roots == r && v.podcast == podcast {
		return ctx
	}
	return context.WithValue(ctx, pictureResultsKey{}, &pictureResults{roots: r, podcast: podcast, each: true, known: map[string]pictureResult{}})
}

func pictureResultsOf(ctx context.Context) *pictureResults {
	v, _ := ctx.Value(pictureResultsKey{}).(*pictureResults)
	return v
}

func (v *pictureResults) load(ctx context.Context, q *sql.Conn) error {
	rows, e := q.QueryContext(ctx, `SELECT sha256,whole,servable FROM picture_checks WHERE podcast_id=? AND rules=?`, v.podcast, pictureRules)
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
}

// find returns what is known without asking the catalogue.
func (v *pictureResults) find(hash string) (result pictureResult, asked bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	result, asked = v.known[hash]
	return result.merge(v.roots.results.picture(v.podcast, hash)), asked || !v.each
}

func (v *pictureResults) add(hash string, result pictureResult) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.known[hash] = result.merge(v.known[hash])
}

// result asks the catalogue at most once. Without an answer the picture is
// examined.
func (v *pictureResults) result(ctx context.Context, use pictureUse, hash string) sql.NullBool {
	found, asked := v.find(hash)
	if found[use].Valid || asked {
		return found[use]
	}
	var stored pictureResult
	e := v.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT whole,servable FROM picture_checks WHERE podcast_id=? AND sha256=? AND rules=?`, v.podcast, hash, pictureRules).Scan(&stored[pictureWhole], &stored[pictureServable])
	})
	if e == nil || errors.Is(e, sql.ErrNoRows) {
		v.add(hash, stored)
	}
	return stored[use]
}

// checkPicture returns what examine finds out about the bytes with this
// digest. Only examine's nil and its unfit error are results about them; any
// other error, for example of a cancelled request, is no result.
func checkPicture(ctx context.Context, use pictureUse, hash string, unfit error, examine func() error) error {
	v := pictureResultsOf(ctx)
	if v == nil {
		return examine()
	}
	known := v.result(ctx, use, hash)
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
	if e != nil && (unseen(e) || !errors.Is(e, unfit)) || ctx.Err() != nil {
		return e
	}
	var result pictureResult
	result[use] = sql.NullBool{Bool: e == nil, Valid: true}
	v.add(hash, result)
	v.roots.results.keepPicture(v.roots.catalogue, v.podcast, hash, result)
	return e
}

// knownPicture reports whether the bytes with this digest are known to be fit.
func knownPicture(ctx context.Context, use pictureUse, hash string) bool {
	v := pictureResultsOf(ctx)
	if v == nil {
		return false
	}
	found, _ := v.find(hash)
	return found[use].Valid && found[use].Bool
}
