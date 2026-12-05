package podcairn

import (
	"context"
	"database/sql"
	"errors"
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
}

// Register before reading the first page. A writer that began before
// registration invalidates conservatively; the mutex excludes partial writes.
func beginManagementCapture(c *catalogue) (managementCapture, func()) {
	c.managementCaptures.Add(1)
	return managementCapture{c: c}, func() { c.managementCaptures.Add(-1) }
}

func (s *managementCapture) read(ctx context.Context, fn func(*sql.Conn) error) error {
	return s.c.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
		if s.started && s.epoch != s.c.managementEpoch {
			return errManagementChanged
		}
		s.started, s.epoch = true, s.c.managementEpoch
		return fn(q)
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

// Only bounded locator pages hold catalogue admission. The caller owns the
// metadata scope and must check its observation epoch again before returning
// any derived result. The optional initial check binds a preview to the
// requested generation before traversing any private evidence.
func capturePagedMetadata(ctx context.Context, id string, read metadataPageReader, validate func(PodcastMeta) error) (m PodcastMeta, result error) {
	var allowed bool
	var compact bool
	var page []nativeLocatorEvidence
	result = read(func(q *sql.Conn) error {
		var e error
		m, e = catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		if validate != nil {
			if e = validate(m); e != nil {
				return e
			}
		}
		allowed, e = catalogueMetadataPolicy(ctx, q, id, &m)
		if e != nil || !allowed {
			return e
		}

		if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, id).Scan(&compact); e != nil {
			return e
		}
		// The initial metadata and first bounded evidence page share one
		// checked connection and epoch. Process evidence outside admission;
		// subsequent pages still yield to other catalogue work.
		page, e = nativeEvidencePage(ctx, q, id, "", compact, 64)
		return e
	})
	if result != nil || !allowed {
		return m, result
	}
	defer func() {
		if !m.metadataClassified {
			m.MetadataContextRestricted = true
		}
	}()
	b := newMetadataBuilder(ctx, m.descriptiveMetadata)
	defer b.close()
	add := func(raw string, guid bool) bool {
		return collectMetadataLocator(&m, raw, guid, b.secret, func(v string) bool { return b.add(v, true) })
	}
	complete := add(m.FeedURL, false) && add(m.ImageURL, false)
	cursor := ""
	for complete {
		for _, item := range page {
			if !add(item.value, item.guid) {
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
			page, e = nativeEvidencePage(ctx, q, id, cursor, compact, 64)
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
