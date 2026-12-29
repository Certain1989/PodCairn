package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

// A redaction context is a snapshot, not catalogue authority. Small contexts
// stay in memory; larger ones use an anonymous temporary SQLite database
// with a fixed page cache, never a partial set of private values. Bloom
// filters only skip impossible candidates: every possible match is checked
// against the exact indexed value. No probabilistic positive disclosure.
const metadataPrefix = 8
const metadataBloomWords = 1 << 16
const metadataSpillChunk = 4 << 20

type metadataBloom []uint64

func metadataHash(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}
func (b metadataBloom) add(s string) {
	h := metadataHash(s)
	a := h & uint64(len(b)*64-1)
	c := (h ^ (h >> 23) ^ (h >> 41)) * 0x9e3779b97f4a7c15 & uint64(len(b)*64-1)
	b[a/64] |= uint64(1) << (a % 64)
	b[c/64] |= uint64(1) << (c % 64)
}
func (b metadataBloom) maybe(s string) bool {
	h := metadataHash(s)
	a := h & uint64(len(b)*64-1)
	c := (h ^ (h >> 23) ^ (h >> 41)) * 0x9e3779b97f4a7c15 & uint64(len(b)*64-1)
	return b[a/64]&(uint64(1)<<(a%64)) != 0 && b[c/64]&(uint64(1)<<(c%64)) != 0
}

type metadataIndex struct {
	db             *sql.DB
	parent         *metadataIndex // whose database this is, if shared
	ctx            context.Context
	refs           atomic.Int64
	cleanup        runtime.Cleanup
	prefix, values metadataBloom
	short          uint8
	longest        int
	digest         string
}

// Scope lifetime is explicit on request and scheduler paths. The runtime
// cleanup is only a fallback for an unscoped internal caller: SQLite's
// temporary database is anonymous and closes even on process termination.
type metadataScopeKey struct{}
type metadataScope struct {
	mu      sync.Mutex
	indexes []*metadataIndex
	closed  bool
	cancel  context.CancelCauseFunc
}

// metadataContext ends when a private value could not be looked up. What is
// found out with it is then neither stored nor delivered, as at the end of the
// request, and the next check starts anew.
type metadataContext struct {
	context.Context
	parent context.Context
}

func (c metadataContext) Err() error {
	if e := c.parent.Err(); e != nil {
		return e
	}
	return c.Context.Err()
}

func metadataLookupFailed(ctx context.Context, e error) {
	if s, ok := ctx.Value(metadataScopeKey{}).(*metadataScope); ok && ctx.Err() == nil {
		slog.Warn("private values could not be compared", "reason", failureReason(e))
		s.cancel(e)
	}
}

func withMetadataScope(ctx context.Context) (context.Context, func()) {
	s := &metadataScope{}
	inner, cancel := context.WithCancelCause(context.WithValue(ctx, metadataScopeKey{}, s))
	s.cancel = cancel
	return metadataContext{inner, ctx}, func() {
		cancel(nil)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.closed = true
		indexes := s.indexes
		s.indexes = nil
		s.mu.Unlock()
		for _, i := range indexes {
			i.release()
		}
	}
}

// withOwnMetadata runs one step in a scope of its own. A failed lookup in it is
// then an ordinary failure of this step, with the usual pause before the next
// attempt, and doesn't end the work around it.
func withOwnMetadata(ctx context.Context, step func(context.Context) error) error {
	scoped, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	e := step(scoped)
	if e != nil && scoped.Err() != nil && ctx.Err() == nil && !errors.Is(e, errCatalogueUncertain) {
		return errBodyRead
	}
	return e
}

func (i *metadataIndex) retain() bool {
	for {
		n := i.refs.Load()
		if n <= 0 {
			return false
		}
		if i.refs.CompareAndSwap(n, n+1) {
			return true
		}
	}
}
func (i *metadataIndex) release() {
	if i.refs.Add(-1) == 0 {
		i.cleanup.Stop()
		if i.parent != nil {
			i.parent.release()
			return
		}
		_ = i.db.Close()
	}
}
func retainMetadataIndex(m *PodcastMeta) (func(), bool) {
	if m == nil || m.metadataIndex == nil {
		return func() {}, true
	}
	i := m.metadataIndex
	return i.release, i.retain()
}
func (i *metadataIndex) attach(ctx context.Context) bool {
	if s, ok := ctx.Value(metadataScopeKey{}).(*metadataScope); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return false
		}
		s.indexes = append(s.indexes, i)
	}
	return true
}

type metadataBuilder struct {
	ctx                             context.Context
	secrets, urls                   map[string]bool
	count, bytes, limit, byteLimit  int
	index                           *metadataIndex
	tx                              *sql.Tx
	secretStmt, lengthStmt, urlStmt *sql.Stmt
	dir                             *os.File
	releaseDisk                     func()
	remaining                       int64
	err                             error
}

func newMetadataBuilder(ctx context.Context, descriptive bool) *metadataBuilder {
	b := &metadataBuilder{ctx: ctx, secrets: map[string]bool{}, urls: map[string]bool{}, limit: maxRedactionInputs, byteLimit: maxRedactionBytes}
	if descriptive {
		b.limit = maxDescriptiveSecrets
		b.byteLimit = maxDescriptiveSecretBytes
	}
	return b
}
func (b *metadataBuilder) close() {
	if b.secretStmt != nil {
		_ = b.secretStmt.Close()
	}
	if b.lengthStmt != nil {
		_ = b.lengthStmt.Close()
	}
	if b.urlStmt != nil {
		_ = b.urlStmt.Close()
	}
	if b.tx != nil {
		_ = b.tx.Rollback()
	}
	if b.index != nil {
		b.index.release()
		b.index = nil
	}
	if b.releaseDisk != nil {
		b.releaseDisk()
		b.releaseDisk = nil
	}
	if b.dir != nil {
		_ = b.dir.Close()
		b.dir = nil
	}
}
func (b *metadataBuilder) reserve(n int64) error {
	if n <= b.remaining {
		b.remaining -= n
		return nil
	}
	if b.releaseDisk != nil {
		b.releaseDisk()
		b.releaseDisk = nil
	}
	amount := max(int64(metadataSpillChunk), n)
	release, e := reserveEssentialDisk(b.dir, amount)
	if e != nil {
		return e
	}
	b.releaseDisk = release
	b.remaining = amount - n
	return nil
}
func (b *metadataBuilder) spill() error {
	dir := os.Getenv("SQLITE_TMPDIR")
	if dir == "" {
		dir = os.TempDir()
	}
	var e error
	b.dir, e = os.Open(dir)
	if e != nil {
		return e
	}
	if e = b.reserve(64 << 10); e != nil {
		return e
	}
	db, e := newScratchIndex(b.ctx, `CREATE TABLE secrets(value BLOB PRIMARY KEY) WITHOUT ROWID; CREATE TABLE lengths(prefix BLOB,n INTEGER,PRIMARY KEY(prefix,n)) WITHOUT ROWID; CREATE TABLE urls(value BLOB PRIMARY KEY) WITHOUT ROWID;`)
	if e != nil {
		return e
	}
	i := &metadataIndex{db: db, ctx: b.ctx, prefix: make(metadataBloom, metadataBloomWords), values: make(metadataBloom, metadataBloomWords)}
	i.refs.Store(1)
	i.cleanup = runtime.AddCleanup(i, func(db *sql.DB) { _ = db.Close() }, db)
	b.index = i
	b.tx, e = db.BeginTx(b.ctx, nil)
	if e != nil {
		return e
	}
	b.secretStmt, e = b.tx.PrepareContext(b.ctx, `INSERT OR IGNORE INTO secrets VALUES(?)`)
	if e != nil {
		return e
	}
	b.lengthStmt, e = b.tx.PrepareContext(b.ctx, `INSERT OR IGNORE INTO lengths VALUES(?,?)`)
	if e != nil {
		return e
	}
	b.urlStmt, e = b.tx.PrepareContext(b.ctx, `INSERT OR IGNORE INTO urls VALUES(?)`)
	if e != nil {
		return e
	}
	for v := range b.secrets {
		if e = b.diskAdd(v, false); e != nil {
			return e
		}
	}
	for v := range b.urls {
		if e = b.diskAdd(v, true); e != nil {
			return e
		}
	}
	b.secrets = nil
	b.urls = nil
	return nil
}
func (b *metadataBuilder) diskAdd(v string, isURL bool) error {
	// Account conservatively for table pages and split overhead in increments,
	// with actual free-space admission, not a limit on the total index size.
	if e := b.reserve(int64(len(v))*4 + 512); e != nil {
		return e
	}
	if isURL {
		_, e := b.urlStmt.ExecContext(b.ctx, []byte(v))
		return e
	}
	result, e := b.secretStmt.ExecContext(b.ctx, []byte(v))
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e != nil || n == 0 {
		return e
	}
	i := b.index
	i.values.add(v)
	i.longest = max(i.longest, len(v))
	if len(v) < metadataPrefix {
		i.short |= uint8(1) << len(v)
		return nil
	}
	prefix := v[:metadataPrefix]
	i.prefix.add(prefix)
	_, e = b.lengthStmt.ExecContext(b.ctx, []byte(prefix), len(v))
	return e
}
func (b *metadataBuilder) add(v string, isURL bool) bool {
	if b.err != nil {
		return false
	}
	if e := b.ctx.Err(); e != nil {
		b.err = e
		return false
	}
	if v == "" {
		return true
	}
	if b.index == nil {
		dst := b.secrets
		if isURL {
			dst = b.urls
		}
		if dst[v] {
			return true
		}
		if b.count < b.limit && len(v) <= b.byteLimit-b.bytes {
			dst[v] = true
			b.count++
			b.bytes += len(v)
			return true
		}
		if e := b.spill(); e != nil {
			b.err = e
			return false
		}
	}
	b.err = b.diskAdd(v, isURL)
	return b.err == nil
}
func (b *metadataBuilder) secret(s string) bool {
	return visitMetadataSecretForms(s, func(v string) bool { return b.add(v, false) })
}
func (b *metadataBuilder) finish(m *PodcastMeta) error {
	if b.err != nil {
		return b.err
	}
	if b.index == nil {
		for v := range b.secrets {
			m.privateMetadata = append(m.privateMetadata, v)
		}
		m.metadataMatcher = newSecretMatcher(m.privateMetadata)
		m.privateNoteURLs = b.urls
		m.metadataClassified = true
		return nil
	}
	if e := b.tx.Commit(); e != nil {
		return e
	}
	b.tx = nil
	h := sha256.New()
	for _, table := range []string{"secrets", "urls"} {
		h.Write([]byte(table))
		var count uint64
		if e := b.index.db.QueryRowContext(b.ctx, `SELECT count(*) FROM `+table).Scan(&count); e != nil {
			return e
		}
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], count)
		h.Write(length[:])
		rows, e := b.index.db.QueryContext(b.ctx, `SELECT value FROM `+table+` ORDER BY value`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var v []byte
			if e = rows.Scan(&v); e != nil {
				rows.Close()
				return e
			}
			binary.BigEndian.PutUint64(length[:], uint64(len(v)))
			h.Write(length[:])
			h.Write(v)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	b.index.digest = hex.EncodeToString(h.Sum(nil))
	if !b.index.attach(b.ctx) {
		return context.Canceled
	}
	m.metadataIndex = b.index
	b.index = nil
	m.metadataClassified = true
	return nil
}

// Lookup failures and cancellation are unsafe, never a negative match. The
// short/long prefix filters and lengths cache are bounded independently of
// history; the exact candidate query is indexed by the complete byte string.
// A candidate wholly inside public (the inspected episode's own GUID, which
// the episode discloses itself) is not a match.
func (i *metadataIndex) contains(ctx context.Context, s, public string) bool {
	defer runtime.KeepAlive(i)
	if i.refs.Load() <= 0 || ctx.Err() != nil {
		return true
	}
	exact := func(v string) bool {
		if public != "" && strings.Contains(public, v) || !i.values.maybe(v) {
			return false
		}
		var found bool
		e := i.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM secrets WHERE value=?)`, []byte(v)).Scan(&found)
		if e != nil {
			metadataLookupFailed(ctx, e)
		}
		return e != nil || found
	}
	cache := map[string][]int{}
	cached := 0
	for pos := 0; pos < len(s); pos++ {
		if pos%256 == 0 && ctx.Err() != nil {
			return true
		}
		remain := len(s) - pos
		for n := 1; n < metadataPrefix && n <= remain; n++ {
			if i.short&(uint8(1)<<n) != 0 && exact(s[pos:pos+n]) {
				return true
			}
		}
		if remain < metadataPrefix {
			continue
		}
		prefix := s[pos : pos+metadataPrefix]
		if !i.prefix.maybe(prefix) {
			continue
		}
		lengths, ok := cache[prefix]
		if !ok {
			rows, e := i.db.QueryContext(ctx, `SELECT n FROM lengths WHERE prefix=? ORDER BY n`, []byte(prefix))
			if e != nil {
				metadataLookupFailed(ctx, e)
				return true
			}
			for rows.Next() {
				var n int
				if e = rows.Scan(&n); e != nil || n < metadataPrefix || n > i.longest {
					rows.Close()
					metadataLookupFailed(ctx, errors.Join(errInspectionUncertain, e))
					return true
				}
				lengths = append(lengths, n)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				metadataLookupFailed(ctx, e)
				return true
			}
			if len(cache) >= 512 || cached+len(lengths) > 32768 {
				clear(cache)
				cached = 0
			}
			if len(lengths) <= 32768 {
				cache[prefix] = lengths
				cached += len(lengths)
			}
		}
		for _, n := range lengths {
			if n > remain {
				break
			}
			if exact(s[pos : pos+n]) {
				return true
			}
		}
	}
	return ctx.Err() != nil
}

// metadataContainsSecret reports whether case-folded text s holds a private
// value of the subscription. While one episode's media is inspected, a private
// value that lies wholly inside that episode's own GUID is not a disclosure:
// titles commonly embed the GUID ("EP-12-final"), and the GUID itself is
// allowed. A private value that extends beyond the GUID still matches.
// Conservative-redaction subscriptions keep every private value.
func metadataContainsSecret(ctx context.Context, m *PodcastMeta, s string) bool {
	m.compared.text(s)
	public := ""
	if m.descriptiveMetadata {
		public = strings.ToLower(strings.TrimSpace(m.episodeGUID))
	}
	if m.metadataIndex != nil {
		return m.metadataIndex.contains(ctx, s, public)
	}
	if m.metadataMatcher != nil {
		return m.metadataMatcher.contains(ctx, s, public)
	}
	for n, secret := range m.privateMetadata {
		if n%256 == 0 && ctx.Err() != nil || strings.Contains(s, secret) && (public == "" || !strings.Contains(public, secret)) {
			return true
		}
	}
	return ctx.Err() != nil
}
func metadataKnownURL(ctx context.Context, m *PodcastMeta, key string) bool {
	m.compared.url(key)
	if i := m.metadataIndex; i != nil {
		defer runtime.KeepAlive(i)
		if i.refs.Load() <= 0 {
			return true
		}
		var found bool
		e := i.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM urls WHERE value=?)`, []byte(key)).Scan(&found)
		if e != nil {
			metadataLookupFailed(ctx, e)
		}
		return e != nil || found
	}
	return m.privateNoteURLs[key]
}
func metadataLongestSecret(m *PodcastMeta) int {
	if m.metadataIndex != nil {
		return m.metadataIndex.longest
	}
	n := 0
	for _, s := range m.privateMetadata {
		n = max(n, len(s))
	}
	return n
}
