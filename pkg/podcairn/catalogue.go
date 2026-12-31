package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

const catalogueName = "podcairn.sqlite"
const catalogueVersion = 40

// SQLite application identifier "PCC1", distinct from local settings "PCS1".
// It identifies the file format; it is not an authentication boundary.
const catalogueApplicationID = 0x50434331

//go:embed catalogue_v36.sql
var catalogueBaseline string

//go:embed catalogue_v37.sql
var catalogueAdditions37 string

//go:embed catalogue_v38.sql
var catalogueAdditions38 string

//go:embed catalogue_v39.sql
var catalogueAdditions39 string

//go:embed catalogue_v40.sql
var catalogueAdditions40 string

// The current schema, and the previous one, which is upgraded to it. Older ones
// need a release in between. A released schema is frozen; later ones add to it.
func catalogueSchemaSQL(version int) string {
	switch version {
	case catalogueVersion - 1:
		return catalogueBaseline + catalogueAdditions37 + catalogueAdditions38 + catalogueAdditions39
	case catalogueVersion:
		return catalogueBaseline + catalogueAdditions37 + catalogueAdditions38 + catalogueAdditions39 + catalogueAdditions40
	}
	return ""
}

func applyCatalogueSchema(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), version int) error {
	ddl := catalogueSchemaSQL(version)
	if ddl == "" {
		return errCatalogue
	}
	_, err := exec(ctx, ddl)
	return err
}

var (
	errCatalogue          = errors.New("catalogue unavailable or invalid")
	errCatalogueNewer     = fmt.Errorf("%w: created by a newer PodCairn", errCatalogue)
	errCatalogueOlder     = fmt.Errorf("%w: created by an unsupported earlier PodCairn", errCatalogue)
	errCatalogueSkipped   = fmt.Errorf("%w: a release in between must open it first", errCatalogueOlder)
	errCatalogueUncertain = errors.New("catalogue recovery required; reopen and reconcile before mutation")
	errRepairUnsupported  = errors.New("repair intent requires supported recovery; held")
)

// catalogue owns one database pool for one private, locked configuration
// root. It is not exposed to HTTP. A failed transaction poisons this handle;
// the caller must reopen and reconcile actual durable state before mutation.
// No callback may hold a transaction across network or filesystem work.
type catalogue struct {
	mu     catalogueAdmission
	saving catalogueAdmission // writers take it before mu, so that a backup can hold them back alone
	// A live export retains its token. A new non-zero-sized allocation
	// after a potentially relevant commit cannot equal a retained older token.
	opmlEpoch          *byte // guarded by mu
	managementEpoch    *byte // management-relevant committed writes
	opmlCaptures       atomic.Int64
	managementCaptures atomic.Int64
	commits            atomic.Uint64 // counted before each commit, under mu
	db                 *sql.DB       // one fresh connection per write
	reads              *sql.DB       // one validated connection, kept between reads
	dir                *os.File      // borrowed from the writer's retained root
	file               *os.File      // retain the exact opened catalogue inode
	archiveID          string
	version            int
	fresh              atomic.Int64 // how long an observation is fresh; zero stands for the shortest time
	schemaCookie       int64        // validated schema, guarded by mu
	scopeDisabled      bool         // an unclassified committed operation requires full checks until revalidation
	readOnly           bool
	requestWait        time.Duration // catalogueRequestWait
	recordWait         time.Duration // recordingWait
	recoveryOnce       sync.Once
	evidence           evidenceCache // guarded by mu
	sending            sendingMessage
	recordedFeeds      sync.Map // podcast to the source whose items this process recorded in full
	fullReads          sync.Map // podcast, its last complete read of the feed in this process, a fullRead
	factsRead          sync.Map // podcast whose publisher facts are complete, or were read in full by this process
	poisoned           chan struct{}
	stopping           chan struct{} // closed once PodCairn stops, after setting stopBy
	stopBy             time.Time
	stopOnce           sync.Once
	closed             atomic.Bool
}

func catalogueURI(path, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = (url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)", "foreign_keys(ON)", "journal_mode(DELETE)", "synchronous(EXTRA)", "trusted_schema(OFF)"}}).Encode()
	return u.String()
}

func cataloguePool(path string) (*sql.DB, error) { return cataloguePoolMode(path, "rw") }
func cataloguePoolMode(path, mode string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", catalogueURI(path, mode))
	if err != nil {
		return nil, errCatalogue
	}
	db.SetMaxOpenConns(1)
	// Validate each physical connection. Discard even on success instead of
	// assuming that connection-local PRAGMAs survive driver reconnects.
	db.SetMaxIdleConns(0)
	return db, nil
}

func checkedCatalogueConn(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, errCatalogue
	}
	for _, p := range [][2]string{{"foreign_keys", "1"}, {"busy_timeout", "5000"}, {"journal_mode", "delete"}, {"synchronous", "3"}, {"trusted_schema", "0"}} {
		var got string
		if err := c.QueryRowContext(ctx, "PRAGMA "+p[0]).Scan(&got); err != nil || got != p[1] {
			_ = c.Raw(func(any) error { return driver.ErrBadConn })
			_ = c.Close()
			return nil, errCatalogue
		}
	}
	return c, nil
}

func catalogueHeaderOK(f *os.File) bool {
	var header [20]byte
	if _, err := f.ReadAt(header[:], 0); err != nil {
		return false
	}
	// Refuse WAL before DSN journal_mode can alter it. Hot DELETE journals
	// are handled by SQLite only after safe-file validation.
	return string(header[:16]) == "SQLite format 3\x00" && header[18] == 1 && header[19] == 1
}

// Reject unsupported schemas before opening a writable SQLite connection,
// including before SQLite can replay a journal belonging to an older writer.
// This header is only an admission check, not a substitute for schema proof.
func catalogueHeaderVersion(f *os.File) (int, error) {
	var raw [12]byte
	if _, err := f.ReadAt(raw[:], 60); err != nil {
		return 0, errCatalogue
	}
	// Offset 68 holds the application identifier; refuse foreign files.
	if binary.BigEndian.Uint32(raw[8:]) != catalogueApplicationID {
		return 0, errCatalogue
	}
	return int(binary.BigEndian.Uint32(raw[:4])), nil
}

func catalogueJournalSafe(dir *os.File) bool {
	// DELETE mode may leave a hot journal after an interrupted transaction.
	// Allow only its restricted, single-link regular file; SQLite reconciles
	// it. Never delete or ignore it and never open a WAL-format catalogue.
	for _, name := range []string{catalogueName + "-wal", catalogueName + "-shm"} {
		if pathExistsAt(dir, name) {
			return false
		}
	}
	j, err := openRegularAt(dir, catalogueName+"-journal", unix.O_RDONLY, 0)
	if errors.Is(err, unix.ENOENT) {
		return true
	}
	if err != nil {
		return false
	}
	ok := privateRegular(j)
	return j.Close() == nil && ok
}

func (c *catalogue) checkFile() error {
	if !catalogueJournalSafe(c.dir) || c.readOnly && pathExistsAt(c.dir, catalogueName+"-journal") {
		return errCatalogue
	}
	f, err := openRegularAt(c.dir, catalogueName, unix.O_RDONLY, 0)
	if err != nil {
		return errCatalogue
	}
	defer f.Close()
	a, e1 := f.Stat()
	b, e2 := c.file.Stat()
	if e1 != nil || e2 != nil || !os.SameFile(a, b) || !privateRegular(f) || !catalogueHeaderOK(f) {
		return errCatalogue
	}
	return nil
}

// openCatalogue never creates a file. The root lock is held before this
// function is called and until after Close. The expected binding comes from
// the independently validated media sentinel, not the database itself.
func openCatalogue(ctx context.Context, dir *os.File, archiveID string, allowPending bool) (*catalogue, error) {
	return openCatalogueMode(ctx, dir, archiveID, allowPending, false)
}
func openCatalogueMode(ctx context.Context, dir *os.File, archiveID string, allowPending, readOnly bool) (*catalogue, error) {
	// A dry run cannot implicitly replay a hot journal or change the DB.
	if !validRootBinding(archiveID) || !catalogueJournalSafe(dir) || readOnly && pathExistsAt(dir, catalogueName+"-journal") {
		return nil, errCatalogue
	}
	if !ownedPrivateDir(dir) {
		return nil, errCatalogue
	}
	flags, mode := unix.O_RDWR, "rw"
	if readOnly {
		flags, mode = unix.O_RDONLY, "ro"
	}
	f, err := openRegularAt(dir, catalogueName, flags, 0)
	if err != nil {
		return nil, errCatalogue
	}
	if !privateRegular(f) || !catalogueHeaderOK(f) {
		_ = f.Close()
		return nil, errCatalogue
	}
	version, err := catalogueHeaderVersion(f)
	if err == nil {
		err = catalogueVersionError(version)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	path := filepath.Join(fdPrefix+strconv.Itoa(int(dir.Fd())), catalogueName)
	db, err := cataloguePoolMode(path, mode)
	if err != nil {
		_ = f.Close()
		return nil, errCatalogue
	}
	reads, err := cataloguePoolMode(path, mode)
	if err != nil {
		_, _ = db.Close(), f.Close()
		return nil, errCatalogue
	}
	// Opening SQLite and parsing the schema costs more than most reads.
	// Every use still checks the file identity and all connection settings.
	reads.SetMaxIdleConns(1)
	c := &catalogue{db: db, reads: reads, dir: dir, file: f, archiveID: archiveID, readOnly: readOnly, requestWait: catalogueRequestWait, recordWait: recordingWait, poisoned: make(chan struct{}), stopping: make(chan struct{})}
	if err := c.read(ctx, func(conn *sql.Conn) error { return conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&c.version) }); err != nil {
		_ = c.Close()
		return nil, err
	}
	// The check reads all pages in the order of their use. On a hard disk or a
	// network share that takes minutes, unless the system has the file in memory.
	// Whether this works does not matter, as the check finds what it can't read.
	if st, err := f.Stat(); err == nil {
		_, _ = io.CopyBuffer(io.Discard, struct{ io.Reader }{backupContextReader{ctx, io.NewSectionReader(f, 0, st.Size())}}, make([]byte, 1<<20))
	}
	if err := c.validate(ctx, allowPending); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// catalogueVersionError names the cause when a catalogue of this application
// has a version that this program cannot use.
func catalogueVersionError(version int) error {
	switch {
	case supportedCatalogueVersion(version):
		return nil
	case version > catalogueVersion:
		return errCatalogueNewer
	case version >= 36 && version < catalogueVersion-1:
		// Released, and upgraded by 2.0.0-beta.6.
		return errCatalogueSkipped
	case version > 0:
		return errCatalogueOlder
	}
	return errCatalogue
}

// initCatalogue is called only during explicit empty-root initialization
// or an explicit native logical restore. Creation is exclusive.
// An interrupted creation leaves a pending/invalid database for reconciliation.
func initCatalogue(ctx context.Context, dir *os.File, archiveID string, permissions archivePermissions) (*catalogue, error) {
	return initCatalogueVersion(ctx, dir, archiveID, permissions, catalogueVersion)
}

// Restore reconstructs the admitted source schema first, before any forward
// transition. No version or DDL supplied by a bundle is executable authority.
func initCatalogueVersion(ctx context.Context, dir *os.File, archiveID string, permissions archivePermissions, version int) (*catalogue, error) {
	if !supportedCatalogueVersion(version) || !permissions.valid() || !validRootBinding(archiveID) || !catalogueJournalSafe(dir) {
		return nil, errCatalogue
	}
	if !ownedPrivateDir(dir) {
		return nil, errCatalogue
	}
	f, err := openRegularAt(dir, catalogueName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, errCatalogue
	}
	defer f.Close()
	if f.Sync() != nil || dir.Sync() != nil {
		return nil, errCatalogue
	}
	db, err := cataloguePool(filepath.Join(fdPrefix+strconv.Itoa(int(dir.Fd())), catalogueName))
	if err != nil {
		return nil, err
	}
	conn, err := checkedCatalogueConn(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err == nil {
		err = applyCatalogueSchema(ctx, tx.ExecContext, version)
		if err == nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO archive(singleton,archive_id,state,permission_profile,owner_uid,owner_gid) VALUES(1,?,'pending',?,?,?)", archiveID, permissions.profile, permissions.uid, permissions.gid)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		_ = db.Close()
		return nil, errCatalogueUncertain
	}
	if errors.Join(conn.Close(), db.Close(), f.Sync(), dir.Sync()) != nil {
		return nil, errCatalogueUncertain
	}
	return openCatalogue(ctx, dir, archiveID, true)
}

func (c *catalogue) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil
	}
	c.evidence.clear()
	err := errors.Join(c.reads.Close(), c.db.Close(), c.file.Close())
	c.db, c.reads = nil, nil
	c.closed.Store(true)
	return err
}

// The coordinator may wait briefly for a short catalogue view to finish.
// HTTP/offline callers retain immediate admission. Never hold a transaction
// over network or filesystem operations; an expensive view still causes
// the worker to yield after a bounded interval.
type schedulerCatalogueContext struct{}

// Already-admitted native coordinator/worker turns and bounded export work
// can queue for the existing mutex. Use normal waiter admission instead of
// competing indefinitely with foreground TryLock calls. Unadmitted HTTP and
// synchronous scheduler callers retain their existing wait budgets.
type catalogueQueuedContext struct{}

// recording is for a step that only records what has already happened, such as
// a file that was received or an address that was used. It must not fail because
// somebody pauses the podcast or because the catalogue is busy, so it can't be
// cancelled and queues for the catalogue. Only that wait has a limit: a step
// whose turn has come is carried out, however long it takes, and also if it
// comes after the limit and nobody else uses the catalogue. Admission of new
// work must not use it.
//
// A caller that wants its own limit sets it on the returned context. Steps
// within it keep that limit. It also applies to a transaction, up to its commit.
func recording(ctx context.Context) context.Context {
	if ctx.Value(recordingContext{}) == true {
		return ctx
	}
	return context.WithValue(context.WithoutCancel(ctx), recordingContext{}, true)
}

type recordingContext struct{}

const (
	recordingWait     = 2 * time.Minute
	recordingStopWait = 5 * time.Second // from the moment PodCairn stops, for all of them
)

// A one-token channel gives admitted waiters a cancellable queue. Immediate
// requests cannot repeatedly steal the token from a waiting protection
// completion. The zero value is usable, including for recovery tests.
type catalogueAdmission struct {
	once  sync.Once
	token chan struct{}
}

func (m *catalogueAdmission) channel() chan struct{} {
	m.once.Do(func() { m.token = make(chan struct{}, 1) })
	return m.token
}
func (m *catalogueAdmission) Lock()   { m.channel() <- struct{}{} }
func (m *catalogueAdmission) Unlock() { <-m.channel() }
func (m *catalogueAdmission) TryLock() bool {
	select {
	case m.channel() <- struct{}{}:
		return true
	default:
		return false
	}
}
func (m *catalogueAdmission) lock(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case m.channel() <- struct{}{}:
		if ctx.Err() != nil {
			m.Unlock()
			return false
		}
		return true
	}
}

// lockFor takes the locks one after the other within one wait.
func (c *catalogue) lockFor(ctx context.Context, locks ...*catalogueAdmission) bool {
	if ctx.Value(recordingContext{}) == true {
		return c.lockRecording(ctx, locks)
	}
	if ctx.Value(catalogueQueuedContext{}) == true {
		return lockAll(ctx, locks)
	}
	if ctx.Err() != nil {
		return false
	}
	if ctx.Value(schedulerCatalogueContext{}) == true {
		wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		return lockAll(wait, locks)
	}
	// Archive work holds the catalogue only for short transactions. A
	// foreground request (a management page or the redirect after a
	// successful save) waits for the current one to finish rather than
	// failing at once. A new episode of a podcast with 10,000 others takes
	// several seconds on a small server.
	wait, cancel := context.WithTimeout(ctx, c.requestWait)
	defer cancel()
	return lockAll(wait, locks)
}

func lockAll(ctx context.Context, locks []*catalogueAdmission) bool {
	for i, m := range locks {
		if !m.lock(ctx) {
			unlockAll(locks[:i])
			return false
		}
	}
	return true
}

func unlockAll(locks []*catalogueAdmission) {
	for _, m := range slices.Backward(locks) {
		m.Unlock()
	}
}

const catalogueRequestWait = 12 * time.Second

func (c *catalogue) lockRecording(ctx context.Context, locks []*catalogueAdmission) bool {
	limit := time.NewTimer(c.recordWait)
	defer limit.Stop()
	stopping := c.stopping
	for i := 0; i < len(locks); {
		if locks[i].TryLock() {
			i++
			continue
		}
		select {
		case locks[i].channel() <- struct{}{}:
			i++
		case <-stopping:
			stopping = nil
			limit.Reset(time.Until(c.stopBy))
		case <-limit.C:
			unlockAll(locks[:i])
			return false
		case <-ctx.Done():
			unlockAll(locks[:i])
			return false
		}
	}
	return true
}

// stop shortens the wait of what is still to be recorded.
func (c *catalogue) stop() {
	c.stopOnce.Do(func() {
		c.stopBy = time.Now().Add(recordingStopWait)
		close(c.stopping)
	})
}

// Read access checks file identity and connection settings. Close all query
// cursors before returning; do not nest a second catalogue read.
func (c *catalogue) read(ctx context.Context, fn func(*sql.Conn) error) (result error) {
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if !c.lockFor(ctx, &c.mu) {
		return errWriterBusy
	}
	defer c.mu.Unlock()
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if c.db == nil || c.checkFile() != nil {
		return errCatalogue
	}
	conn, err := checkedCatalogueConn(ctx, c.reads)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			// Keep only a connection whose last use ended normally.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		if e := conn.Close(); e != nil && !errors.Is(e, sql.ErrConnDone) && result == nil {
			result = errCatalogue
		}
	}()
	return fn(conn)
}

// write is deliberately short and serialized. Invariants spanning tables
// are verified before COMMIT. On any commit error the connection is discarded
// (Rollback after Commit is not sufficient), and this handle cannot write or
// read again. SQL error text may contain private fields; callers report typed
// diagnostics rather than emitting raw errors to logs or HTTP.
// Called with c.mu held. Wake the service supervisor immediately; no
// new operation can use this handle again even before shutdown completes.
func (c *catalogue) poison() {
	c.requireRecovery()
}

// A durable unresolved intent may require restart even when SQLite itself
// is healthy. Signal without waiting for a contended catalogue mutex.
func (c *catalogue) requireRecovery() {
	c.recoveryOnce.Do(func() { close(c.poisoned) })
}
func (c *catalogue) recoveryRequired() bool {
	select {
	case <-c.poisoned:
		return true
	default:
		return false
	}
}

func (c *catalogue) write(ctx context.Context, fn func(*sql.Tx) error) error {
	return c.writeTransaction(ctx, 0, fn, checkCatalogueInvariants, true)
}

// writeLarge is write for a save that can add more than the usual reservation,
// up to about growth bytes.
func (c *catalogue) writeLarge(ctx context.Context, growth int64, fn func(*sql.Tx) error) error {
	return c.writeTransaction(ctx, growth, fn, checkCatalogueInvariants, true)
}

// Schema transitions use the same checked transaction, reservation, rollback
// and poison-on-uncertainty mechanism as ordinary writes, but must validate
// against the destination schema before committing. Only the stopped-writer
// upgrade path supplies a different validator.
func (c *catalogue) writeValidated(ctx context.Context, fn func(*sql.Tx) error, validate func(context.Context, catalogueQuery) error) error {
	return c.writeTransaction(ctx, 0, fn, validate, false)
}

func (c *catalogue) writeTransaction(ctx context.Context, growth int64, fn func(*sql.Tx) error, validate func(context.Context, catalogueQuery) error, ordinary bool) (result error) {
	if validate == nil {
		return errCatalogue
	}
	if c.readOnly {
		return errCatalogue
	}
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if !c.lockFor(ctx, &c.saving, &c.mu) {
		return errWriterBusy
	}
	defer c.saving.Unlock()
	defer c.mu.Unlock()
	if c.db == nil || c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if c.checkFile() != nil {
		return errCatalogue
	}
	// A DELETE journal may contain the pre-transaction database pages.
	// Reserve conservatively for the existing database and bounded growth.
	st, err := c.file.Stat()
	if err != nil || st.Size() < 0 {
		return errBudget
	}
	need, err := checkedArchiveBytes(st.Size(), max(growth, 64<<20))
	if err != nil {
		return err
	}
	release, err := reserveEssentialDisk(c.dir, need)
	if err != nil {
		// The catalogue cannot reserve its own safe transaction. Never
		// recursively write or bypass the reservation to record a denial.
		var denied *diskReservationDenied
		if ordinary && errors.As(err, &denied) {
			return errors.Join(err, errStorageEvidenceUnavailable)
		}
		return err
	}
	defer release()
	conn, err := checkedCatalogueConn(ctx, c.db)
	if err != nil {
		return err
	}
	// Connection close can make even a committed result uncertain. This
	// defer runs after transaction cleanup but before the catalogue unlock.
	defer func() {
		if e := conn.Close(); e != nil && !errors.Is(e, sql.ErrConnDone) {
			c.poison()
			result = errCatalogueUncertain
		}
	}()
	// Observe the actual statements prepared on this checked physical
	// connection, including trigger/FK actions, rather than relying on each
	// caller to correctly declare its write scope. Unknown changes invalidate.
	opmlActive, managementActive := c.opmlCaptures.Load() != 0, c.managementCaptures.Load() != 0
	var mutation *catalogueMutation
	if ordinary && c.version == catalogueVersion && !c.scopeDisabled {
		var cookie int64
		if conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&cookie) != nil || cookie != c.schemaCookie {
			return errCatalogue
		}
		mutation = newCatalogueMutation(ctx)
	}
	var changed func() (bool, bool)
	if opmlActive || managementActive || mutation != nil {
		changed = observeCatalogueWrites(conn, c.version, opmlActive, managementActive, mutation)
	}
	// A cancel at the commit would leave open whether it was saved. It takes
	// effect in the statements, and for the last time right before the commit.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return errCatalogue
	}
	defer tx.Rollback()
	if err = fn(tx); err == nil {
		if mutation != nil {
			err = mutation.validate(ctx, tx)
		} else {
			err = validate(ctx, tx)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		rollbackErr := tx.Rollback()
		var se *sqlite.Error
		// Primary SQLite codes: IOERR, FULL and CORRUPT make the writer
		// uncertain even if the driver reports a successful rollback.
		const sqliteIOErr, sqliteFull, sqliteCorrupt = 10, 13, 11
		fatalSQLite := errors.As(err, &se) && (se.Code()&255 == sqliteIOErr || se.Code()&255 == sqliteFull || se.Code()&255 == sqliteCorrupt)
		if fatalSQLite || (rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) && !noTransaction(conn)) {
			c.poison()
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return errors.Join(errCatalogueUncertain, err)
		}
		return err
	}
	c.commits.Add(1)
	c.evidence.forget(mutation)
	// A failed commit does not prove rollback; require a fresh writer.
	if err = tx.Commit(); err != nil {
		c.poison()
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return errCatalogueUncertain
	}
	if mutation != nil && mutation.full {
		// The canonical dependency plan is not a proof about a modified schema.
		// Retain the full checker on this handle after an unclassified commit.
		c.scopeDisabled = true
	}
	opmlChanged, managementChanged := true, true
	if changed != nil {
		opmlChanged, managementChanged = changed()
	}
	if opmlChanged {
		c.opmlEpoch = new(byte)
	}
	if managementChanged {
		c.managementEpoch = new(byte)
	}
	return nil
}

// SQLite itself undoes a transaction whose statement was cancelled, and then
// refuses the rollback because there is none left. Only if that is so can
// another one begin.
func noTransaction(conn *sql.Conn) bool {
	ctx := context.Background()
	if _, e := conn.ExecContext(ctx, "BEGIN"); e != nil {
		return false
	}
	_, e := conn.ExecContext(ctx, "ROLLBACK")
	return e == nil
}

type catalogueQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Canonical cross-table invariants. Lifecycle validation always checks the
// complete set. Ordinary writes may prove that a predicate cannot change.
func catalogueInvariantQueries() []catalogueInvariant {
	checks := []catalogueInvariant{
		acquisitionRuleInvariant(),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM publisher_relocation_hints h JOIN podcasts p ON p.podcast_id=h.podcast_id WHERE /*affected*/ (h.source_generation>p.source_generation OR h.generation>p.generation))`, "h.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM publisher_show_origin o JOIN podcasts p ON p.podcast_id=o.podcast_id WHERE /*affected*/ (o.source_generation>p.source_generation OR o.generation>p.generation))`, "o.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM publisher_episode_projection d JOIN podcasts p ON p.podcast_id=d.podcast_id JOIN episodes e ON e.podcast_id=d.podcast_id AND e.episode_id=d.episode_id WHERE /*affected*/ (e.phase!='archived' OR d.source_generation>p.source_generation OR d.generation>p.generation))`, "d.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM publisher_identity_links l JOIN podcasts p ON p.podcast_id=l.podcast_id WHERE /*affected*/ (l.source_generation>p.source_generation OR l.generation>p.generation))`, "l.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM publisher_deferrals d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE /*affected*/ (d.source_generation>p.source_generation OR d.generation>p.generation OR NOT EXISTS(SELECT 1 FROM publisher_deferral_witnesses w WHERE w.podcast_id=d.podcast_id AND w.kind=d.kind AND w.value=d.value)))`, "d.podcast_id"),
		{query: trustedNetworkRows, networkRules: true},
		{query: notificationSettingsSQL, notificationConfig: true},
		globalInvariant(`SELECT EXISTS(SELECT 1 FROM notification_incidents i WHERE i.delivery_revision!='' AND NOT EXISTS(SELECT 1 FROM notification_settings s WHERE s.singleton=1 AND s.enabled=1 AND s.revision=i.delivery_revision))`),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM podcasts WHERE /*affected*/ (retired NOT IN (0,1) OR (retired=1 AND paused!=1)))`, "podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM podcasts p WHERE /*affected*/ ((p.accepted_generation IS NOT NULL AND p.observed_item_count!=(SELECT count(*) FROM accepted_items a WHERE a.podcast_id=p.podcast_id)) OR (p.accepted_generation IS NULL AND EXISTS(SELECT 1 FROM accepted_items a WHERE a.podcast_id=p.podcast_id))))`, "p.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM podcasts p LEFT JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE /*affected*/ (f.podcast_id IS NULL OR f.claim_key!=p.folder_claim_key OR f.exact_name!=p.folder_name))`, "p.podcast_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM episodes e LEFT JOIN path_claims p ON p.podcast_id=e.podcast_id AND p.episode_id=e.episode_id WHERE /*affected*/ (e.phase='archived' AND p.episode_id IS NULL))`, "e.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM episodes e LEFT JOIN intents i ON i.episode_id=e.episode_id WHERE /*affected*/ ((e.phase IN ('acquiring','prepared') AND (i.txn_id IS NULL OR i.kind!='acquire' OR i.phase!=e.phase)) OR (i.kind='acquire' AND i.phase='published_cleanup' AND e.phase!='archived') OR (i.kind='repair' AND e.phase!='archived') OR (i.kind='acquire' AND i.phase IN ('acquiring','prepared') AND e.phase!=i.phase AND e.phase!='held')))`, "e.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id LEFT JOIN path_claims p ON p.podcast_id=e.podcast_id AND p.episode_id=e.episode_id WHERE /*affected*/ (i.final_name IS NOT NULL AND (p.episode_id IS NULL OR p.exact_name!=i.final_name)))`, "i.episode_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON e.podcast_id=p.podcast_id WHERE /*affected*/ (e.ordinal>=p.next_ordinal OR e.locator_source_generation>p.source_generation))`, "e.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM path_claims p JOIN path_claims q ON p.podcast_id=q.podcast_id AND p.stem_key=q.stem_key AND p.claim_key!=q.claim_key WHERE /*affected*/ (p.reason='owned'))`, "p.podcast_id"),
	}
	checks = append(checks,
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM artwork_evidence a JOIN path_claims p ON p.podcast_id=a.podcast_id AND p.claim_key=a.claim_key WHERE /*affected*/ (p.reason!='sidecar' OR p.exact_name!='cover.jpg'))`, "a.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM podcasts p WHERE /*affected*/ (p.held_reason='deletion-in-progress' AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)))`, "p.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM deletion_intents d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE /*affected*/ (p.generation!=d.generation OR p.paused!=1 OR p.retired!=1 OR p.held_reason IS NOT 'deletion-in-progress' OR EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=p.podcast_id)))`, "d.podcast_id"),
		podcastInvariant(deletionClaimInvariant(), "f.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM deletion_intents d JOIN path_claims p ON p.podcast_id=d.podcast_id WHERE /*affected*/ (NOT EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.claim_key=p.claim_key)))`, "d.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM deletion_intents d WHERE /*affected*/ (d.phase='catalogue' AND EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.phase!='removed')))`, "d.podcast_id"),
	)
	checks = append(checks,
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id WHERE /*affected*/ (e.phase='archived' AND (e.format IS NULL OR substr(n.exact_name,-length(e.format)-1)!='.'||e.format)))`, "e.episode_id"),
		// Composite foreign keys already bind an asset to its episode's podcast
		// and a chapter image to its parent's podcast; the remaining scope and
		// kind relations are checked per affected podcast or asset.
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets a JOIN companion_assets p ON p.asset_id=a.parent_id WHERE /*affected*/ (a.episode_id IS NOT p.episode_id OR p.kind!='chapters' OR a.kind!='chapter-art'))`, "a.podcast_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets WHERE /*affected*/ ((kind='chapter-art')!=(parent_id IS NOT NULL)))`, "asset_id"),
		globalInvariant(`SELECT EXISTS(SELECT 1 FROM repair_alternate_sources a JOIN intents i ON i.txn_id=a.txn_id WHERE i.kind<>'repair' OR i.repair_source_kind<>'upstream')`),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM archived_alternate_sources a JOIN episodes e ON e.episode_id=a.episode_id WHERE /*affected*/ (e.phase NOT IN ('prepared','archived','held')))`, "e.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id WHERE /*affected*/ (e.phase!='archived' OR e.final_size IS NOT i.size OR e.final_sha256 IS NOT i.sha256 OR EXISTS(SELECT 1 FROM intents a WHERE a.episode_id=e.episode_id) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id)))`, "e.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id LEFT JOIN path_claims n ON n.episode_id=e.episode_id WHERE /*affected*/ (n.reason IS NOT 'owned' OR e.phase NOT IN ('prepared','archived') OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id AND NOT EXISTS(SELECT 1 FROM protected_deletion_dirs pd WHERE pd.podcast_id=d.podcast_id))))`, "e.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM intents i WHERE /*affected*/ (i.kind='repair' AND i.cancel_stage_mode IS NOT NULL AND ((i.prepared_sha256 IS NOT NULL OR i.phase='repair_preview') AND i.cancel_stage_mode != CASE WHEN EXISTS(SELECT 1 FROM protected_originals p WHERE p.episode_id=i.episode_id) THEN 384 ELSE (SELECT CASE permission_profile WHEN 'shared' THEN 416 ELSE 384 END FROM archive WHERE singleton=1) END OR (EXISTS(SELECT 1 FROM protected_originals p WHERE p.episode_id=i.episode_id) OR EXISTS(SELECT 1 FROM archive WHERE permission_profile='private')) AND i.cancel_stage_mode!=384)))`, "i.episode_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE /*affected*/ (i.kind='repair' AND i.prepared_format IS NOT NULL AND i.prepared_format IS NOT e.format))`, "i.episode_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM artwork_intents i JOIN path_claims p ON p.podcast_id=i.podcast_id AND p.claim_key=i.claim_key LEFT JOIN artwork_evidence a ON a.podcast_id=p.podcast_id AND a.claim_key=p.claim_key WHERE /*affected*/ (p.reason!='sidecar' OR p.exact_name!='cover.jpg' OR (i.phase='published_cleanup' AND (a.sha256 IS NOT i.sha256 OR a.size IS NOT i.size)) OR (i.phase!='published_cleanup' AND a.sha256 IS NOT NULL) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=i.podcast_id)))`, "i.podcast_id"),
		catalogueInvariant{query: `SELECT EXISTS(SELECT 1 FROM delivery_checks c WHERE NOT EXISTS(SELECT 1 FROM rss_global g WHERE g.activation_id IS NOT NULL) AND c.podcast_id IS NOT NULL)`, since: 40},
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM rss_grants WHERE /*affected*/ 1 GROUP BY podcast_id HAVING count(*)>8)`, "podcast_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM capacity_revalidations v JOIN episodes e ON e.episode_id=v.episode_id WHERE /*affected*/ (e.podcast_id!=v.podcast_id))`, "e.episode_id"),
		podcastInvariant(fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM capacity_revalidations WHERE /*affected*/ 1 GROUP BY podcast_id HAVING count(*)>%d)`, maxSupportedFeedItems), "podcast_id"),
	)
	checks = append(checks, assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_verifications v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE /*affected*/ (a.state!='retained' OR a.sha256 IS NOT v.baseline_sha256 OR v.checked_at IS NULL))`, "v.asset_id"))
	checks = append(checks,
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_declarations d LEFT JOIN companion_assets p ON p.asset_id=d.parent_id WHERE /*affected*/ ((d.parent_id IS NOT NULL AND (p.episode_id IS NOT d.episode_id OR p.kind!='chapters')) OR (d.current_id IS NULL AND NOT EXISTS(SELECT 1 FROM companion_assets a WHERE a.asset_id=d.declaration_id AND a.podcast_id=d.podcast_id AND a.state='pending')) OR (d.current_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=d.declaration_id AND v.asset_id=d.current_id))))`, "d.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_versions v JOIN companion_declarations d ON d.declaration_id=v.declaration_id JOIN companion_assets a ON a.asset_id=v.asset_id WHERE /*affected*/ (a.state!='retained' OR a.episode_id IS NOT d.episode_id OR a.kind!=d.kind OR a.mime!=d.mime OR a.language!=d.language OR a.parent_id IS NOT d.parent_id))`, "v.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_version_links l WHERE /*affected*/ (NOT EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=l.declaration_id AND v.asset_id=l.asset_id)))`, "l.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_versions v JOIN companion_declarations d ON d.declaration_id=v.declaration_id WHERE /*affected*/ (v.podcast_id!=d.podcast_id OR v.source_generation>d.source_generation OR v.last_generation>d.generation))`, "v.podcast_id"),
	)
	// Per-write scope: rows joined here share the anchor by equality or by a
	// composite foreign key, so a change can only violate an invariant under
	// a podcast or asset key captured from the changed row. A changed table
	// without such a key selects the complete query.
	checks = append(checks, podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_overflow o JOIN podcasts p ON p.podcast_id=o.podcast_id WHERE /*affected*/ (o.source_generation>p.source_generation))`, "o.podcast_id"))
	checks = append(checks,
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id JOIN deletion_intents d ON d.podcast_id=a.podcast_id WHERE /*affected*/ (NOT EXISTS(SELECT 1 FROM deletion_files df WHERE df.podcast_id=d.podcast_id AND df.exact_name='companion-'||a.asset_id||'.asset') OR NOT EXISTS(SELECT 1 FROM protected_deletion_dirs pd WHERE pd.podcast_id=d.podcast_id)))`, "a.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE /*affected*/ (a.state!='retained' OR a.storage_kind!='file' OR a.body IS NOT NULL OR EXISTS(SELECT 1 FROM companion_verifications v WHERE v.asset_id=f.asset_id)))`, "f.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets a WHERE /*affected*/ (a.storage_kind='file' AND NOT EXISTS(SELECT 1 FROM companion_files f WHERE f.asset_id=a.asset_id)))`, "a.asset_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_file_intents i WHERE /*affected*/ (EXISTS(SELECT 1 FROM deletion_intents di WHERE di.podcast_id=i.podcast_id)))`, "i.podcast_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_file_observations v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE /*affected*/ (v.checked_at IS NULL OR ((v.status IN ('verified','mismatch')) != (v.observed_sha256 IS NOT NULL)) OR (v.status='verified' AND v.observed_sha256 IS NOT a.sha256)))`, "v.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_blob_repair_previews v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE /*affected*/ (a.state!='retained' OR a.sha256!=v.expected_sha256 OR v.expires_at IS NULL OR EXISTS(SELECT 1 FROM companion_files f WHERE f.asset_id=a.asset_id)))`, "v.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_blob_repair_history h JOIN companion_assets a ON a.asset_id=h.asset_id WHERE /*affected*/ (a.sha256!=h.expected_sha256 OR a.state!='retained' OR h.repaired_at IS NULL))`, "h.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_file_repairs v JOIN companion_assets a ON a.asset_id=v.asset_id JOIN companion_files f ON f.asset_id=v.asset_id WHERE /*affected*/ (a.state!='retained' OR a.sha256!=v.expected_sha256 OR f.size!=v.size OR (v.phase!='receiving' AND v.expires_at IS NULL) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=v.podcast_id)))`, "v.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_file_repair_history h JOIN companion_assets a ON a.asset_id=h.asset_id JOIN companion_files f ON f.asset_id=h.asset_id WHERE /*affected*/ (a.sha256!=h.expected_sha256 OR f.size!=h.size OR h.repaired_at IS NULL))`, "h.asset_id"),
	)

	checks = append(checks,
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM wavpack_correction_bindings b JOIN companion_declarations d ON d.declaration_id=b.declaration_id WHERE /*affected*/ (d.kind!='wavpack-correction' OR d.episode_id IS NULL OR b.source_generation>d.source_generation OR b.base_locator=d.locator))`, "d.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_declarations d WHERE /*affected*/ (d.kind='wavpack-correction' AND (d.episode_id IS NULL OR d.mime!='audio/x-wavpack-correction' OR NOT EXISTS(SELECT 1 FROM wavpack_correction_bindings b WHERE b.declaration_id=d.declaration_id AND b.source_generation=d.source_generation))))`, "d.podcast_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM wavpack_correction_proofs w JOIN companion_assets a ON a.asset_id=w.asset_id WHERE /*affected*/ (a.kind!='wavpack-correction' OR a.state!='retained'))`, "w.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets a WHERE /*affected*/ (a.kind='wavpack-correction' AND a.state='retained' AND NOT EXISTS(SELECT 1 FROM wavpack_correction_proofs w WHERE w.asset_id=a.asset_id)))`, "a.asset_id"))
	checks = append(checks, assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_representation_mimes m JOIN companion_assets a ON a.asset_id=m.asset_id WHERE /*affected*/ (a.kind!='transcript' OR a.state!='retained'))`, "m.asset_id"), podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_intent_mimes m JOIN companion_file_intents i ON i.podcast_id=m.podcast_id JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE /*affected*/ (d.kind!='transcript'))`, "m.podcast_id"))
	checks = append(checks,
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_audio c JOIN companion_assets a ON a.asset_id=c.asset_id WHERE /*affected*/ (a.kind!='audio' OR a.state!='retained'))`, "c.asset_id"),
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets a WHERE /*affected*/ (a.kind='audio' AND a.state='retained' AND NOT EXISTS(SELECT 1 FROM companion_audio c WHERE c.asset_id=a.asset_id)))`, "a.asset_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_intent_audio c JOIN companion_file_intents i ON i.podcast_id=c.podcast_id JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE /*affected*/ (d.kind!='audio' OR i.phase='receiving'))`, "c.podcast_id"),
		// Shared images belong to the show, a recording to its own episode.
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM supplement_roles r JOIN companion_declarations d ON d.declaration_id=r.declaration_id WHERE /*affected*/ (d.locator!=r.locator OR d.kind!=CASE WHEN r.role IN ('image','person') THEN 'artwork' WHEN r.role='note-image' THEN 'note-image' ELSE 'audio' END OR d.episode_id IS NOT CASE WHEN r.role IN ('image','person','note-image') THEN NULL ELSE r.episode_id END))`, "r.podcast_id"))
	checks = append(checks,
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_removals v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE /*affected*/ (a.kind!='audio' AND EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=coalesce(a.parent_id,a.asset_id)) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=v.podcast_id) OR EXISTS(SELECT 1 FROM companion_file_repairs f WHERE f.asset_id=v.asset_id)))`, "v.asset_id"),
		episodeInvariant(`SELECT EXISTS(SELECT 1 FROM audio_changes c JOIN episodes e ON e.episode_id=c.episode_id WHERE /*affected*/ (e.phase!='archived' OR c.changes=0 AND c.state NOT IN ('observed','settled')))`, "c.episode_id"))
	checks = append(checks, podcastInvariant(`SELECT EXISTS(SELECT 1 FROM companion_caption_declarations c JOIN companion_declarations d ON d.declaration_id=c.declaration_id WHERE /*affected*/ (d.kind!='transcript'))`, "d.podcast_id"))
	checks = append(checks,
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM artwork_roles r JOIN podcasts p ON p.podcast_id=r.podcast_id WHERE /*affected*/ (r.source_generation>p.source_generation OR r.last_generation>p.generation))`, "r.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM artwork_roles r WHERE /*affected*/ (r.fallback_asset_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM artwork_roles old JOIN companion_versions v ON v.declaration_id=old.declaration_id AND v.podcast_id=old.podcast_id AND v.source_generation=old.source_generation WHERE old.podcast_id=r.podcast_id AND old.episode_key=r.episode_key AND old.role=r.role AND old.first_generation<=r.fallback_generation AND old.last_generation>=r.fallback_generation AND v.asset_id=r.fallback_asset_id)))`, "r.podcast_id"),
		podcastInvariant(`SELECT EXISTS(SELECT 1 FROM artwork_roles WHERE /*affected*/ 1 GROUP BY podcast_id,episode_key HAVING count(DISTINCT role)!=CASE WHEN episode_key='' THEN 3 ELSE 2 END OR max(CASE WHEN role='itunes' THEN last_generation END)!=max(CASE WHEN role='media' THEN last_generation END) OR (episode_key='' AND max(CASE WHEN role='rss' THEN last_generation END)!=max(CASE WHEN role='itunes' THEN last_generation END)))`, "podcast_id"))
	return append(checks, vocabularyInvariants()...)
}

func readCatalogueInvariantVersion(ctx context.Context, q catalogueQuery) (int, error) {
	var version int
	if q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || !supportedCatalogueVersion(version) {
		return 0, errCatalogue
	}
	return version, nil
}

func checkCatalogueInvariant(ctx context.Context, q catalogueQuery, check catalogueInvariant, query string, args ...any) error {
	if check.notificationConfig {
		_, e := readNotificationSettings(ctx, q)
		return e
	}
	if check.networkRules {
		rows, e := q.QueryContext(ctx, query, args...)
		if e != nil {
			return errCatalogue
		}
		_, e = readTrustedNetworkRules(rows)
		return e
	}
	if check.rulePatterns {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return errCatalogue
		}
		defer rows.Close()
		for rows.Next() {
			var pattern string
			if rows.Scan(&pattern) != nil || pattern == "" || !validFilters([]string{pattern}) {
				return errCatalogue
			}
		}
		if rows.Err() != nil || rows.Close() != nil {
			return errCatalogue
		}
		return nil
	}
	var bad bool
	if err := q.QueryRowContext(ctx, query, args...).Scan(&bad); err != nil || bad {
		return errCatalogue
	}
	return nil
}

func checkCatalogueInvariants(ctx context.Context, q catalogueQuery) error {
	version, e := readCatalogueInvariantVersion(ctx, q)
	if e != nil {
		return e
	}
	for _, check := range catalogueInvariantQueries() {
		if version < check.since {
			continue
		}
		if e := checkCatalogueInvariant(ctx, q, check, check.query); e != nil {
			return e
		}
	}
	return nil
}

// SQLite creates these planner statistics tables itself (ANALYZE, PRAGMA
// optimize). Only their exact built-in definitions are outside the canonical
// schema identity; any other schema object, including a variant, is not.
var sqliteStatisticsTables = map[string]string{
	"sqlite_stat1": "CREATE TABLE sqlite_stat1(tbl,idx,stat)",
	"sqlite_stat4": "CREATE TABLE sqlite_stat4(tbl,idx,neq,nlt,ndlt,sample)",
}

func schemaDigest(ctx context.Context, q catalogueQuery) (string, error) {
	rows, err := q.QueryContext(ctx, "SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type,name")
	if err != nil {
		return "", errCatalogue
	}
	defer rows.Close()
	h := sha256.New()
	enc := json.NewEncoder(h)
	for rows.Next() {
		var a, b, d string
		var s sql.NullString
		if rows.Scan(&a, &b, &d, &s) != nil {
			return "", errCatalogue
		}
		if want, ok := sqliteStatisticsTables[b]; ok && a == "table" && d == b && s.Valid && s.String == want {
			continue
		}
		if enc.Encode([]any{a, b, d, s}) != nil {
			return "", errCatalogue
		}
	}
	if rows.Err() != nil || rows.Close() != nil {
		return "", errCatalogue
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Compare the actual schema with the executable baseline, not a hash stored
// in the potentially corrupt DB. This also detects missing triggers/indexes.
func supportedCatalogueVersion(version int) bool { return catalogueSchemaSQL(version) != "" }

// Only the expected schema, built from embedded canonical SQL, is
// immutable. Cache successful results per version for the process lifetime;
// every actual catalogue still gets a fresh schema and integrity check.
var expectedSchemaDigests sync.Map

func expectedSchemaDigest(ctx context.Context, version int) (string, error) {
	if ctx.Err() != nil || !supportedCatalogueVersion(version) {
		return "", errCatalogue
	}
	if cached, ok := expectedSchemaDigests.Load(version); ok {
		return cached.(string), nil
	}
	digest, err := buildExpectedSchemaDigest(ctx, version)
	if err != nil || ctx.Err() != nil {
		return "", errCatalogue
	}
	expectedSchemaDigests.Store(version, digest)
	return digest, nil
}

func buildExpectedSchemaDigest(ctx context.Context, version int) (string, error) {
	if !supportedCatalogueVersion(version) {
		return "", errCatalogue
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return "", errCatalogue
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err = applyCatalogueSchema(ctx, db.ExecContext, version); err != nil {
		return "", errCatalogue
	}
	return schemaDigest(ctx, db)
}

func (c *catalogue) validate(ctx context.Context, allowPending bool) error {
	return c.read(ctx, func(conn *sql.Conn) error {
		if e := validateCatalogueQuery(ctx, conn, c.archiveID, allowPending, false); e != nil {
			return e
		}
		if e := conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&c.schemaCookie); e != nil {
			return errCatalogue
		}
		c.scopeDisabled = false
		return nil
	})
}

// Check an exact, independently defined schema and binding, including SQLite
// consistency and foreign keys. A migration must additionally prove that its
// destination-specific application invariants and preserved data hold.
func validateCatalogueStructure(ctx context.Context, conn catalogueQuery, archiveID string, allowPending, full bool, version int, want string) error {
	var actual int
	var id, state string
	var application int64
	if conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&actual) != nil || actual != version || want == "" || conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application) != nil || application != catalogueApplicationID {
		return errCatalogue
	}
	got, err := schemaDigest(ctx, conn)
	if err != nil || got != want {
		return errCatalogue
	}
	if conn.QueryRowContext(ctx, "SELECT archive_id,state FROM archive WHERE singleton=1").Scan(&id, &state) != nil || id != archiveID || (!allowPending && state != "active") {
		return errCatalogue
	}
	var result string
	check := "PRAGMA quick_check(1)"
	if full {
		check = "PRAGMA integrity_check(1)"
	}
	if conn.QueryRowContext(ctx, check).Scan(&result) != nil || result != "ok" {
		return errCatalogue
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return errCatalogue
	}
	bad := rows.Next()
	closeErr := rows.Close()
	if bad || rows.Err() != nil || closeErr != nil {
		return errCatalogue
	}
	return nil
}

func validateCatalogueQuery(ctx context.Context, conn catalogueQuery, archiveID string, allowPending, full bool) error {
	var version int
	if conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || !supportedCatalogueVersion(version) {
		return errCatalogue
	}
	want, err := expectedSchemaDigest(ctx, version)
	if err != nil {
		return err
	}
	if err := validateCatalogueStructure(ctx, conn, archiveID, allowPending, full, version, want); err != nil {
		return err
	}
	if err := checkCatalogueInvariants(ctx, conn); err != nil {
		return err
	}
	if e := validateAdminLabels(ctx, conn); e != nil {
		return e
	}
	rows, e := conn.QueryContext(ctx, `SELECT mime FROM companion_representation_mimes UNION SELECT mime FROM companion_intent_mimes`)
	if e != nil {
		return errCatalogue
	}
	defer rows.Close()
	for rows.Next() {
		var typ string
		if e = rows.Scan(&typ); e != nil || !validTranscriptRepresentation(typ) {
			return errCatalogue
		}
	}
	if rows.Err() != nil || rows.Close() != nil {
		return errCatalogue
	}
	if full {
		checkBodies := func(query string) error {
			rows, e := conn.QueryContext(ctx, query)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var b []byte
				var h string
				if e = rows.Scan(&b, &h); e != nil || catalogueDigest(b) != h {
					return errCatalogue
				}
			}
			return rows.Err()
		}
		if e := checkBodies(`SELECT body,sha256 FROM companion_assets WHERE state='retained' AND storage_kind='inline'`); e != nil {
			return e
		}
		return checkBodies(`SELECT candidate,expected_sha256 FROM companion_blob_repair_previews`)
	}
	return nil
}

// Classification never lets an unsupported repair fall through to acquiring
// recovery. A held or unknown intent remains untouched.
func acquisitionRecoveryPhase(kind, phase string) (string, error) {
	if kind == "repair" {
		return "", errRepairUnsupported
	}
	if kind != "acquire" {
		return "", errCatalogue
	}
	switch phase {
	case "acquiring", "prepared", "published_cleanup":
		return phase, nil
	}
	return "", errCatalogue
}

func catalogueDigest(b []byte) string { h := sha256.Sum256(b); return fmt.Sprintf("%x", h) }

// Full offline recovery integrity check, including indexes and constraints.
func (c *catalogue) fullIntegrity(ctx context.Context) error {
	return c.read(ctx, func(conn *sql.Conn) error { return validateCatalogueQuery(ctx, conn, c.archiveID, false, true) })
}

func deletionClaimInvariant() string {
	query := `SELECT EXISTS(SELECT 1 FROM deletion_files f LEFT JOIN path_claims p ON p.podcast_id=f.podcast_id AND p.claim_key=f.claim_key LEFT JOIN episodes e ON e.episode_id=f.episode_id LEFT JOIN artwork_evidence a ON a.podcast_id=f.podcast_id AND a.claim_key=f.claim_key WHERE /*affected*/ p.claim_key IS NULL OR p.exact_name!=f.exact_name OR p.episode_id IS NOT f.episode_id OR (f.episode_id IS NOT NULL AND (p.reason!='owned' OR NOT (e.phase='archived' AND e.final_sha256 IS f.sha256 AND e.final_size IS f.size OR e.phase!='archived' AND e.final_sha256 IS NULL AND f.file_inode='absent'))) OR (f.episode_id IS NULL AND (p.reason!='sidecar' OR a.sha256 IS NOT f.sha256 OR a.size IS NOT f.size)))`
	// The name leads to the extra directly; a search for each file would compare
	// all files of the podcast with all its extras.
	query = strings.Replace(query, " WHERE /*affected*/ p.claim_key IS NULL OR", " WHERE /*affected*/ NOT EXISTS(SELECT 1 FROM companion_files cf JOIN companion_assets ca ON ca.asset_id=cf.asset_id WHERE ca.asset_id=substr(f.exact_name,11,length(f.exact_name)-16) AND ca.podcast_id=f.podcast_id AND f.exact_name='companion-'||ca.asset_id||'.asset' AND f.claim_key=f.exact_name AND f.episode_id IS NULL AND f.sha256=ca.sha256 AND f.size=cf.size) AND (p.claim_key IS NULL OR", 1)
	return query + ")"
}
