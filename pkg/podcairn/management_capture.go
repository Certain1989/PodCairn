package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var errManagementChanged = errors.New("catalogue changed during management capture")

// A multi-page read must not combine an old disclosure proof or old health
// evidence with new catalogue rows. Short connection scopes permit scheduler
// turns between pages; relevant committed writes invalidate this capture.
// This is separate from OPML's narrower relevance observer because verification
// and retry changes DO affect administrative health and explorer results.
type managementCapture struct {
	c       *catalogue
	started bool
	epoch   *byte
	held    *sql.Conn // set while the whole capture owns the catalogue
}

// Register before reading the first page. A writer that began before
// registration invalidates conservatively; the mutex excludes partial writes.
func beginManagementCapture(c *catalogue) (managementCapture, func()) {
	c.managementCaptures.Add(1)
	return managementCapture{c: c}, func() { c.managementCaptures.Add(-1) }
}

func (s *managementCapture) read(ctx context.Context, fn func(*sql.Conn) error) error {
	if s.held != nil {
		if e := ctx.Err(); e != nil {
			return e
		}
		return fn(s.held)
	}
	return s.c.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
		if s.started && s.epoch != s.c.managementEpoch {
			return errManagementChanged
		}
		s.started, s.epoch = true, s.c.managementEpoch
		return fn(q)
	})
}

// catalogueReader is the catalogue itself or a capture of it.
type catalogueReader interface {
	read(context.Context, func(*sql.Conn) error) error
}

// managementHold bounds how long one page may keep writers waiting. Downloads
// queue for their short transactions and lose nothing by it.
const managementHold = 5 * time.Second

// captureStable reads a view that consists of several parts. It first yields to
// other work between the parts. While downloads run, something is written every
// few moments, so a view that a write interrupted is read once more in one
// piece: writers wait, and the result is consistent. view must only read
// through the capture it is given.
func captureStable[T any](ctx context.Context, c *catalogue, view func(context.Context, *managementCapture) (T, error)) (T, error) {
	v, e := func() (T, error) {
		s, release := beginManagementCapture(c)
		defer release()
		return view(ctx, &s)
	}()
	if !errors.Is(e, errManagementChanged) {
		return v, e
	}
	e = c.readHeld(ctx, func(hold context.Context, q *sql.Conn) error {
		v, e = view(hold, &managementCapture{c: c, held: q})
		return e
	})
	if e != nil {
		var none T
		return none, e
	}
	return v, nil
}

// readHeld runs a read of several parts in one piece while writers wait.
func (c *catalogue) readHeld(ctx context.Context, view func(context.Context, *sql.Conn) error) error {
	queued, cancel := context.WithTimeout(context.WithValue(ctx, catalogueQueuedContext{}, true), expensivePageTime)
	defer cancel()
	return c.read(queued, func(q *sql.Conn) error {
		// The time spent waiting for a long write is not the writers' loss.
		hold, cancel := context.WithTimeout(queued, managementHold)
		defer cancel()
		return view(hold, q)
	})
}

func (s *managementCapture) check(ctx context.Context) error {
	return s.read(ctx, func(*sql.Conn) error { return ctx.Err() })
}

// A capture supplies its own relevance observer. Management health needs the
// broad epoch; filter preview uses the narrower disclosure epoch. Sharing the
// evidence traversal does not make these two observation scopes interchangeable.
type metadataPageReader func(func(*sql.Conn) error) error

func (s *managementCapture) metadata(ctx context.Context, id string) (PodcastMeta, error) {
	return capturePagedMetadata(ctx, id, func(fn func(*sql.Conn) error) error { return s.read(ctx, fn) }, nil)
}

// Begin several captures on one checked connection instead of opening one
// per podcast. A podcast's own error (such as a missing row) is returned for
// that podcast only; continuation pages and the redaction index are
// still built per podcast by the caller, inside its own metadata scope.
func (s *managementCapture) beginMetadata(ctx context.Context, ids []string) (map[string]metadataCaptureStart, map[string]error, error) {
	starts, failed := make(map[string]metadataCaptureStart, len(ids)), map[string]error{}
	e := s.read(ctx, func(q *sql.Conn) error {
		for _, id := range ids {
			if _, seen := starts[id]; seen {
				continue
			}
			if _, seen := failed[id]; seen {
				continue
			}
			start, e := beginMetadataCapture(ctx, q, id, nil)
			if e != nil {
				failed[id] = e
				continue
			}
			starts[id] = start
		}
		return ctx.Err()
	})
	return starts, failed, e
}

func (s *managementCapture) finishMetadata(ctx context.Context, id string, start metadataCaptureStart) (PodcastMeta, error) {
	return start.finish(ctx, id, func(fn func(*sql.Conn) error) error { return s.read(ctx, fn) })
}

// Only bounded locator pages hold catalogue admission. The caller owns the
// metadata scope and must check its observation epoch again before returning
// any derived result. The optional initial check binds a preview to the
// requested generation before traversing any private evidence.
func capturePagedMetadata(ctx context.Context, id string, read metadataPageReader, validate func(PodcastMeta) error) (PodcastMeta, error) {
	var start metadataCaptureStart
	if e := read(func(q *sql.Conn) (e error) {
		start, e = beginMetadataCapture(ctx, q, id, validate)
		return e
	}); e != nil {
		return start.m, e
	}
	return start.finish(ctx, id, read)
}

// The first phase of one podcast's capture: its catalogue row, disclosure
// policy and first bounded evidence page, all on one checked connection.
type metadataCaptureStart struct {
	m                PodcastMeta
	allowed, compact bool
	page             []nativeLocatorEvidence
}

func beginMetadataCapture(ctx context.Context, q *sql.Conn, id string, validate func(PodcastMeta) error) (s metadataCaptureStart, e error) {
	if s.m, e = managementMeta(ctx, q, id); e != nil {
		return s, e
	}
	if validate != nil {
		if e = validate(s.m); e != nil {
			return s, e
		}
	}
	if s.allowed, e = catalogueMetadataPolicy(ctx, q, id, &s.m); e != nil || !s.allowed {
		return s, e
	}
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, id).Scan(&s.compact); e != nil {
		return s, e
	}
	// The initial metadata and first bounded evidence page share one
	// checked connection and epoch. Process evidence outside admission;
	// subsequent pages still yield to other catalogue work.
	s.page, e = nativeEvidencePage(ctx, q, id, "", s.compact, 64)
	return s, e
}

func (s metadataCaptureStart) finish(ctx context.Context, id string, read metadataPageReader) (m PodcastMeta, result error) {
	m, page := s.m, s.page
	if !s.allowed {
		return m, nil
	}
	defer func() {
		if !m.metadataClassified {
			m.MetadataContextRestricted = true
		}
	}()
	b := newMetadataBuilder(ctx, m.descriptiveMetadata)
	defer b.close()
	add := func(raw string, kind locatorEvidence) bool {
		return collectMetadataLocator(&m, raw, kind, b.secret, func(v string) bool { return b.add(v, true) })
	}
	complete := add(m.FeedURL, evidenceFeed) && add(m.ImageURL, evidenceLocator)
	cursor := ""
	for complete {
		for _, item := range page {
			if !add(item.value, item.kind) {
				complete = false
				break
			}
			cursor = item.value
		}
		if !complete || len(page) < 64 {
			break
		}
		if e := read(func(q *sql.Conn) error {
			var e error
			page, e = nativeEvidencePage(ctx, q, id, cursor, s.compact, 64)
			return e
		}); e != nil {
			return m, e
		}
	}
	if b.err != nil {
		return m, b.err
	}
	if complete {
		if e := b.finish(&m); e != nil {
			return m, e
		}
	}
	return m, ctx.Err()
}
