package podcairn

import (
	"context"
	"database/sql"
	"errors"
)

var errManagementChanged = errors.New("catalogue changed during management capture")

// A multi-page read must not combine an old disclosure proof or old health
// evidence with new catalogue rows. Short connection scopes permit scheduler
// turns between pages; every committed write invalidates this exact capture.
// This is separate from OPML's narrower relevance observer because verification
// and retry changes DO affect administrative health and explorer results.
type managementCapture struct {
	c       *catalogue
	started bool
	epoch   *byte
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

// Reuse the native privacy classifier's policy, locator traversal and complete
// evidence builder. Only bounded locator pages hold the catalogue mutex. The
// index is private, ephemeral, and scoped to the current archive in the caller.
func (s *managementCapture) metadata(ctx context.Context, id string) (m PodcastMeta, result error) {
	var version int
	var compact bool
	result = s.read(ctx, func(q *sql.Conn) error {
		var e error
		m, e = catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		version, e = catalogueMetadataPolicy(ctx, q, id, &m)
		if e != nil || version == 0 {
			return e
		}
		if version < 4 {
			return errCatalogue
		}
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, id).Scan(&compact)
	})
	if result != nil || version == 0 {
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
		var page []nativeLocatorEvidence
		if e := s.read(ctx, func(q *sql.Conn) error {
			var e error
			page, e = nativeEvidencePage(ctx, q, id, cursor, compact, 64)
			return e
		}); e != nil {
			return m, e
		}
		for _, item := range page {
			if !add(item.value, item.guid) {
				complete = false
				break
			}
			cursor = item.value
		}
		if len(page) < 64 {
			break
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
