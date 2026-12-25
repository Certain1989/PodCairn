package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"modernc.org/sqlite"
)

// Snapshot the minimum outline and disclosure evidence under the existing
// catalogue admission. Neither disk staging, label qualification nor XML
// escaping holds the catalogue mutex. The snapshot is private, anonymous and budgeted;
// it has no persistent representation or independent storage authority.
func stageCatalogueOPML(ctx context.Context, c *catalogue, origin string) (*rssSpool, error) {
	snapshot, e := captureCatalogueOPML(ctx, c, origin)
	if e != nil {
		return nil, e
	}
	defer snapshot.close()
	return renderCatalogueOPML(ctx, c, snapshot)
}

// Chunks are bounded working sets, not an export size ceiling. A potentially
// export-relevant commit between chunks invalidates the entire attempt. The
// caller never sees an incomplete or mixed-generation export. No new
// connection topology or persistent snapshot is required.
var errOPMLChanged = errors.New("catalogue changed during export snapshot")

const opmlEvidencePage = 64
const opmlCaptureSlice = 20 * time.Millisecond

// OPML captures outline fields, eligibility (including archive scope), and
// the complete disclosure evidence and identity roles. These few maintenance
// mutations do not enter any of those queries. Default to invalidation for
// every other write, even if its statement ultimately changes no rows. The
// exemptions are specific to the reviewed schema; future schemas must be
// checked before enabling them. SQLite's existing driver reports every
// prepared mutation, including trigger and foreign-key actions. This is
// change observation, not an authorization or confidentiality boundary.
func opmlIrrelevantAction(action sqlite.AuthorizerActionCode, table, column, db string) bool {
	switch action {
	case sqlite.AuthRead, sqlite.AuthSelect, sqlite.AuthFunction, sqlite.AuthTransaction, sqlite.AuthSavepoint, sqlite.AuthRecursive:
		return true
	case sqlite.AuthPragma:
		return table == "user_version" && column == ""
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if db != "main" {
			return false
		}
		if table == "acknowledged_problems" || table == "server_answers" || table == "publisher_item_facts" || table == "picture_checks" || table == "delivery_checks" || table == "notification_settings" || table == "notification_incidents" || table == "upstream_retry" || table == "requalification_retry" || table == "admin_labels" || table == "admin_label_assignments" {
			return true
		}
		if action == sqlite.AuthUpdate {
			switch table {
			case "archive":
				return verificationProgressColumn(column)
			case "podcasts":
				return column == "last_changed_at" || column == "etag" || column == "last_modified"
			case "episodes":
				return column == "checked_at" || column == "verification_status"
			}
		}
	}
	return false
}

func verificationProgressColumn(column string) bool {
	switch column {
	case "verification_started", "verification_cursor", "verification_pass_complete", "verification_bytes", "verification_objects", "verification_class", "verification_wrapped", "verification_cover_podcast_cursor", "verification_cover_claim_cursor", "verification_companion_cursor":
		return true
	default:
		return false
	}
}

// Management views include verification, retries, labels, generation and
// last activity. Do not reuse the OPML exemption list for them. The only
// reviewed write exemptions are HTTP validator maintenance and the
// scheduler's internal verification progress fields.
// A read-only transaction cannot change a view. Every other mutation,
// including a trigger side effect or an unknown action, is relevant.
func managementIrrelevantAction(action sqlite.AuthorizerActionCode, table, column, db string) bool {
	switch action {
	case sqlite.AuthRead, sqlite.AuthSelect, sqlite.AuthFunction, sqlite.AuthTransaction, sqlite.AuthSavepoint, sqlite.AuthRecursive:
		return true
	case sqlite.AuthPragma:
		return table == "user_version" && column == ""
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if db != "main" {
			return false
		}
		if table == "picture_checks" || table == "delivery_checks" || table == "notification_settings" || table == "notification_incidents" {
			return true
		}
		if action == sqlite.AuthUpdate {
			switch table {
			case "archive":
				return verificationProgressColumn(column)
			case "podcasts":
				return column == "etag" || column == "last_modified"
			}
		}
	}
	return false
}

// Each catalogue.write obtains a fresh checked physical connection (no idle
// pool). Observe both active scopes with the same authorizer. Inactive scopes,
// unsupported schemas and observation failures invalidate conservatively.
// Consult only after successful commit; rollback cannot invalidate a capture.
func observeCatalogueWrites(conn *sql.Conn, version int, opml, management bool, mutation *catalogueMutation) func() (bool, bool) {
	opmlChanged := !opml || version != catalogueVersion
	managementChanged := !management || version != catalogueVersion
	if opmlChanged && managementChanged && mutation == nil {
		return func() (bool, bool) { return true, true }
	}
	e := conn.Raw(func(raw any) error {
		observer, ok := raw.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errCatalogue
		}
		if mutation != nil {
			hooks, ok := raw.(sqlite.HookRegisterer)
			if !ok {
				mutation.full = true
			} else {
				hooks.RegisterPreUpdateHook(mutation.row)
			}
		}
		return observer.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, db, _ string) sqlite.AuthorizerReturnCode {
			if mutation != nil {
				mutation.statement(action, table, column, db)
			}
			if !opmlChanged && !opmlIrrelevantAction(action, table, column, db) {
				opmlChanged = true
			}
			if !managementChanged && !managementIrrelevantAction(action, table, column, db) {
				managementChanged = true
			}
			return sqlite.AuthorizerOK
		})
	})
	if e != nil {
		if mutation != nil {
			mutation.full = true
		}
		return func() (bool, bool) { return true, true }
	}
	return func() (bool, bool) { return opmlChanged, managementChanged }
}

type opmlCapture struct {
	started                      bool
	epoch                        *byte
	after, current, locatorAfter string
	ids                          []string
	compact                      bool
}

// Observe write scopes only while a capture can use the distinction. The
// counter is registered before the first page. A writer that began before
// registration advances the token conservatively, and no page can read its
// uncommitted state (both use the same catalogue mutex).
func (c *catalogue) beginOPMLCapture() func() {
	c.opmlCaptures.Add(1)
	return func() { c.opmlCaptures.Add(-1) }
}

func captureCatalogueOPML(ctx context.Context, c *catalogue, origin string) (*rssSpool, error) {
	release := c.beginOPMLCapture()
	defer release()
	// A changing catalogue must not monopolize disk or the writer indefinitely.
	// Retry a fresh point-in-time snapshot; persistent relevant changes are
	// an explicit temporary conflict, never permission to mix old and new data.
	for attempt := 0; attempt < 3; attempt++ {
		snapshot := &rssSpool{ctx: ctx, dir: c.dir}
		var capture opmlCapture
		for {
			part, done, e := capture.page(ctx, c, origin)
			if e == nil {
				_, e = snapshot.Write(part)
			}
			if e != nil {
				snapshot.close()
				if errors.Is(e, errOPMLChanged) {
					break
				}
				return nil, e
			}
			if done {
				return snapshot, nil
			}
			// Give a waiting scheduler turn a chance to acquire the existing
			// catalogue admission before the next export read section.
			timer := time.NewTimer(6 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				snapshot.close()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, errWriterBusy
}

func (s *opmlCapture) page(ctx context.Context, c *catalogue, origin string) ([]byte, bool, error) {
	var part bytes.Buffer
	w := bufio.NewWriterSize(&part, 64<<10)
	done := false
	// Queue only the separately admitted export's bounded capture section,
	// not an exclusive lock for the whole export. Re-check the commit token
	// before consuming another record. Foreground wait budgets are unchanged.
	readCtx := context.WithValue(ctx, catalogueQueuedContext{}, true)
	e := c.read(readCtx, func(conn *sql.Conn) error {
		if s.started && s.epoch != c.opmlEpoch {
			return errOPMLChanged
		}
		s.started, s.epoch = true, c.opmlEpoch
		start := time.Now()
		for units := 0; units < subscriptionPageSize; units++ {
			if e := ctx.Err(); e != nil {
				return e
			}
			if units > 0 && (time.Since(start) >= opmlCaptureSlice || part.Len()+w.Buffered() >= rssSpoolMemory) {
				break
			}
			if s.current != "" {
				page, e := nativeEvidencePage(ctx, conn, s.current, s.locatorAfter, s.compact, opmlEvidencePage)
				if e != nil {
					return e
				}
				for _, v := range page {
					if e = writeOutlineEvidence(w, v.value, v.kind); e != nil {
						return e
					}
					s.locatorAfter = v.value
				}
				if len(page) < opmlEvidencePage {
					if e = w.WriteByte(2); e != nil {
						return e
					}
					s.current, s.locatorAfter = "", ""
				}
				continue
			}
			if len(s.ids) == 0 {
				ids, e := catalogueIDPage(ctx, conn, s.after, origin != "", subscriptionPageSize)
				if e != nil {
					return e
				}
				if len(ids) == 0 {
					done = true
					break
				}
				s.ids = ids
			}
			id := s.ids[0]
			s.ids, s.after = s.ids[1:], id
			if e := s.startRecord(ctx, c, conn, origin, id, w); e != nil {
				return e
			}
		}
		return w.Flush()
	})
	return part.Bytes(), done, e
}

func (s *opmlCapture) startRecord(ctx context.Context, c *catalogue, conn *sql.Conn, origin, id string, w *bufio.Writer) error {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	m, e := catalogueMeta(ctx, conn, id)
	if e != nil {
		return e
	}
	if origin == "" {
		if m.Retired {
			return nil
		}
		if m.Invalid {
			return errCatalogue
		}
	}
	link := m.FeedURL
	if origin != "" {
		link = origin + "/archive/" + id + "/feed.xml"
	}
	if m.MetadataHistoryUnknown || m.MetadataContextRestricted {

		if e = w.WriteByte(0); e != nil {
			return e
		}
		if e = writeOutlineField(w, publicMeta(m).Title, maxXMLField); e != nil {
			return e
		}
		return writeOutlineField(w, link, maxLocatorBytes)
	}
	mode := byte(1)
	if m.descriptiveMetadata {
		mode |= 2
	}
	if m.SourceGeneration == 0 {
		mode |= 4
	}
	if e = w.WriteByte(mode); e != nil {
		return e
	}
	if e = writeOutlineField(w, m.Title, maxXMLField); e != nil {
		return e
	}
	if e = writeOutlineField(w, link, maxLocatorBytes); e != nil {
		return e
	}
	if e = writeOutlineEvidence(w, m.FeedURL, evidenceFeed); e != nil {
		return e
	}
	if e = writeOutlineEvidence(w, m.ImageURL, evidenceLocator); e != nil {
		return e
	}
	if e = conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?)`, id).Scan(&s.compact); e != nil {
		return e
	}
	s.current = id
	return nil
}

// Evidence record roles: 0 locator, 1 GUID, 3 published link, 4 the feed's own
// address; 2 ends the outline's evidence.
func writeOutlineEvidence(w *bufio.Writer, raw string, kind locatorEvidence) error {
	role := byte(0)
	switch kind {
	case evidenceGUID:
		role = 1
	case evidenceLink:
		role = 3
	case evidenceFeed:
		role = 4
	}
	if e := w.WriteByte(role); e != nil {
		return e
	}
	return writeOutlineField(w, raw, maxLocatorBytes)
}

func renderCatalogueOPML(ctx context.Context, c *catalogue, snapshot *rssSpool) (*rssSpool, error) {
	r, e := snapshot.reader()
	if e != nil {
		return nil, e
	}
	spool := &rssSpool{ctx: ctx, dir: c.dir}
	e = writeOPML(spool, func(add func(PodcastMeta) error) error {
		reader := bufio.NewReaderSize(r, 64<<10)
		for {
			if e := ctx.Err(); e != nil {
				return e
			}
			mode, e := reader.ReadByte()
			if e == io.EOF {
				return nil
			}
			if e != nil {
				return e
			}
			title, e := readOutlineField(reader, maxXMLField)
			if e != nil {
				return e
			}
			link, e := readOutlineField(reader, maxLocatorBytes)
			if e != nil {
				return e
			}
			if mode != 0 {
				if mode&1 == 0 || mode > 7 {
					return errCatalogue
				}
				m := PodcastMeta{Title: title, descriptiveMetadata: mode&2 != 0, SourceGeneration: 1}
				if mode&4 != 0 {
					m.SourceGeneration = 0
				}
				out, e := nativePublicMeta(ctx, &m, func(check func(string, locatorEvidence) bool) (bool, error) {
					complete := true
					for {
						if e := ctx.Err(); e != nil {
							return false, e
						}
						role, e := reader.ReadByte()
						if e != nil {
							return false, e
						}
						if role == 2 {
							return complete, nil
						}
						kind := evidenceLocator
						switch role {
						case 0:
						case 1:
							kind = evidenceGUID
						case 3:
							kind = evidenceLink
						case 4:
							kind = evidenceFeed
						default:
							return false, errCatalogue
						}
						raw, e := readOutlineField(reader, maxLocatorBytes)
						if e != nil {
							return false, e
						}
						// Even if proof fails, consume the rest of this record; never qualify
						// a partially inspected title or mistake evidence for the next outline.
						if complete && !check(raw, kind) {
							complete = false
						}
					}
				})
				if e != nil {
					return e
				}
				title = out.Title
			}
			if e = add(PodcastMeta{Title: title, FeedURL: link}); e != nil {
				return e
			}
		}
	})
	if e != nil {
		spool.close()
		return nil, e
	}
	return spool, nil
}

func writeOutlineField(w *bufio.Writer, s string, limit int) error {
	if len(s) > limit {
		return errXMLBounds
	}
	if e := binary.Write(w, binary.LittleEndian, uint32(len(s))); e != nil {
		return e
	}
	_, e := w.WriteString(s)
	return e
}
func readOutlineField(r *bufio.Reader, limit int) (string, error) {
	var n uint32
	if e := binary.Read(r, binary.LittleEndian, &n); e != nil {
		return "", e
	}
	if uint64(n) > uint64(limit) {
		return "", errXMLBounds
	}
	b := make([]byte, int(n))
	_, e := io.ReadFull(r, b)
	return string(b), e
}
