package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

//go:embed catalogue_v2.sql
var catalogueMigration string

//go:embed catalogue_v3.sql
var catalogueMigrationV3 string

const catalogueName = "podcairn.sqlite"

//go:embed catalogue_v4.sql
var catalogueMigrationV4 string

//go:embed catalogue_v5.sql
var catalogueMigrationV5 string

//go:embed catalogue_v6.sql
var catalogueMigrationV6 string

//go:embed catalogue_v7.sql
var catalogueMigrationV7 string

//go:embed catalogue_v8.sql
var catalogueMigrationV8 string

//go:embed catalogue_v9.sql
var catalogueMigrationV9 string

//go:embed catalogue_v10.sql
var catalogueMigrationV10 string

//go:embed catalogue_v11.sql
var catalogueMigrationV11 string

//go:embed catalogue_v12.sql
var catalogueMigrationV12 string

//go:embed catalogue_v13.sql
var catalogueMigrationV13 string

//go:embed catalogue_v14.sql
var catalogueMigrationV14 string

//go:embed catalogue_v15.sql
var catalogueMigrationV15 string

//go:embed catalogue_v16.sql
var catalogueMigrationV16 string

//go:embed catalogue_v17.sql
var catalogueMigrationV17 string

//go:embed catalogue_v18.sql
var catalogueMigrationV18 string

const catalogueVersion = 18

var (
	errCatalogue          = errors.New("catalogue unavailable or invalid")
	errCatalogueUncertain = errors.New("catalogue recovery required; reopen and reconcile before mutation")
	errRepairUnsupported  = errors.New("repair intent requires supported recovery; held")
)

// catalogue owns one database pool for one private, locked configuration
// root. It is not exposed to HTTP. A failed transaction poisons this handle;
// the caller must reopen and reconcile actual durable state before mutation.
// No callback may hold a transaction across network or filesystem work.
type catalogue struct {
	mu sync.Mutex
	// A live export retains its token. A new non-zero-sized allocation
	// after a potentially relevant commit cannot equal a retained older token.
	opmlEpoch          *byte // guarded by mu
	managementEpoch    *byte // management-relevant committed writes
	opmlCaptures       atomic.Int64
	managementCaptures atomic.Int64
	db                 *sql.DB
	dir                *os.File // borrowed from the writer's retained root
	file               *os.File // retain the exact opened catalogue inode
	archiveID          string
	version            int
	readOnly           bool
	recoveryOnce       sync.Once
	poisoned           chan struct{}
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

func privateRegular(f *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&0777 == 0600 && st.Nlink == 1 && st.Uid == uint32(os.Geteuid())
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
	st, err := dir.Stat()
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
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
	db, err := cataloguePoolMode(filepath.Join(fdPrefix+strconv.Itoa(int(dir.Fd())), catalogueName), mode)
	if err != nil {
		_ = f.Close()
		return nil, errCatalogue
	}
	c := &catalogue{db: db, dir: dir, file: f, archiveID: archiveID, readOnly: readOnly, poisoned: make(chan struct{})}
	if err := c.read(ctx, func(conn *sql.Conn) error { return conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&c.version) }); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := c.validate(ctx, allowPending); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// initCatalogue is called only during explicit empty-root initialization
// or an explicit native logical restore. Creation is exclusive.
// An interrupted creation leaves a pending/invalid database for reconciliation.
func initCatalogue(ctx context.Context, dir *os.File, archiveID string) (*catalogue, error) {
	return initCatalogueVersion(ctx, dir, archiveID, catalogueVersion)
}
func initCatalogueVersion(ctx context.Context, dir *os.File, archiveID string, version int) (*catalogue, error) {
	if !supportedCatalogueVersion(version) || !validRootBinding(archiveID) || !catalogueJournalSafe(dir) {
		return nil, errCatalogue
	}
	st, err := dir.Stat()
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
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
	tx, err := conn.BeginTx(ctx, nil)
	if err == nil {
		_, err = tx.ExecContext(ctx, catalogueMigration)
		if err == nil && version >= 3 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV3)
		}
		if err == nil && version >= 4 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV4)
		}
		if err == nil && version >= 5 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV5)
		}
		if err == nil && version >= 6 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV6)
		}
		if err == nil && version >= 7 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV7)
		}
		if err == nil && version >= 8 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV8)
		}
		if err == nil && version >= 9 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV9)
		}
		if err == nil && version >= 10 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV10)
		}
		if err == nil && version >= 11 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV11)
		}
		if err == nil && version >= 12 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV12)
		}
		if err == nil && version >= 13 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV13)
		}
		if err == nil && version >= 14 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV14)
		}
		if err == nil && version >= 15 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV15)
		}
		if err == nil && version >= 16 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV16)
		}
		if err == nil && version >= 17 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV17)
		}
		if err == nil && version >= 18 {
			_, err = tx.ExecContext(ctx, catalogueMigrationV18)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO archive(singleton,archive_id,state) VALUES(1,?,'pending')", archiveID)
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
	err := errors.Join(c.db.Close(), c.file.Close())
	c.db = nil
	return err
}

// The coordinator may wait briefly for a short catalogue view to finish.
// HTTP/offline callers retain immediate admission. Never hold a transaction
// over network or filesystem operations; an expensive view still causes
// the worker to yield after a bounded interval.
type schedulerCatalogueContext struct{}

// Scoped deletion and admitted export work can queue for the existing mutex
// without occupying the poll coordinator. Use normal mutex waiter admission
// instead of competing indefinitely with foreground TryLock calls. This
// never extends ordinary scheduler or management wait budgets.
type catalogueQueuedContext struct{}

func (c *catalogue) lockFor(ctx context.Context) bool {
	if ctx.Value(catalogueQueuedContext{}) == true {
		if ctx.Err() != nil {
			return false
		}
		c.mu.Lock()
		// Waiting is confined to separately admitted work. On cancellation, wait
		// for the current catalogue holder to exit, then do no further work.
		if ctx.Err() != nil {
			c.mu.Unlock()
			return false
		}
		return true
	}
	if c.mu.TryLock() {
		return true
	}
	if ctx.Value(schedulerCatalogueContext{}) != true {
		return false
	}
	deadline := time.NewTimer(250 * time.Millisecond)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-tick.C:
			if c.mu.TryLock() {
				return true
			}
		}
	}
}

// Read access also checks the file identity and per-connection settings. All
// query cursors must be closed inside the callback; a second nested query on
// the single connection while a cursor is live is prohibited.
func (c *catalogue) read(ctx context.Context, fn func(*sql.Conn) error) (result error) {
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if !c.lockFor(ctx) {
		return errWriterBusy
	}
	defer c.mu.Unlock()
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if c.db == nil || c.checkFile() != nil {
		return errCatalogue
	}
	conn, err := checkedCatalogueConn(ctx, c.db)
	if err != nil {
		return err
	}
	defer func() {
		if conn.Close() != nil && result == nil {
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

func (c *catalogue) write(ctx context.Context, fn func(*sql.Tx) error) (result error) {
	if c.readOnly {
		return errCatalogue
	}
	if c.recoveryRequired() {
		return errCatalogueUncertain
	}
	if !c.lockFor(ctx) {
		return errWriterBusy
	}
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
	need, err := checkedArchiveBytes(st.Size(), 64<<20)
	if err != nil {
		return err
	}
	release, err := reserveSharedDisk(c.dir, need)
	if err != nil {
		return err
	}
	defer release()
	conn, err := checkedCatalogueConn(ctx, c.db)
	if err != nil {
		return err
	}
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
	var changed func() (bool, bool)
	if opmlActive || managementActive {
		changed = observeCatalogueWrites(conn, c.version, opmlActive, managementActive)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return errCatalogue
	}
	defer tx.Rollback()
	if err = fn(tx); err == nil {
		err = checkCatalogueInvariants(ctx, tx)
	}
	if err != nil {
		rollbackErr := tx.Rollback()
		var se *sqlite.Error
		fatal := errors.As(err, &se) && (se.Code()&255 == 10 || se.Code()&255 == 13 || se.Code()&255 == 11)
		if fatal || rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			c.poison()
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return errors.Join(errCatalogueUncertain, err)
		}
		return err
	}
	if err = tx.Commit(); err != nil {
		c.poison()
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return errCatalogueUncertain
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

type catalogueQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// These are cross-table constraints, not just checks at the API boundary.
// They are checked on open, in every mutating transaction and on restore.
func checkCatalogueInvariants(ctx context.Context, q catalogueQuery) error {
	checks := []string{
		`SELECT EXISTS(SELECT 1 FROM podcasts WHERE coalesce(json_extract(filters,'$.retired'),0) NOT IN (0,1) OR (json_extract(filters,'$.retired')=1 AND paused!=1))`,
		`SELECT EXISTS(SELECT 1 FROM podcasts p WHERE (p.accepted_generation IS NOT NULL AND p.observed_item_count!=(SELECT count(*) FROM accepted_items a WHERE a.podcast_id=p.podcast_id)) OR (p.accepted_generation IS NULL AND EXISTS(SELECT 1 FROM accepted_items a WHERE a.podcast_id=p.podcast_id)))`,
		`SELECT EXISTS(SELECT 1 FROM podcasts p LEFT JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE f.podcast_id IS NULL OR f.claim_key!=p.folder_claim_key OR f.exact_name!=p.folder_name)`,
		`SELECT EXISTS(SELECT 1 FROM episodes e LEFT JOIN path_claims p ON p.podcast_id=e.podcast_id AND p.episode_id=e.episode_id WHERE e.phase='archived' AND p.episode_id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM episodes e LEFT JOIN intents i ON i.episode_id=e.episode_id WHERE (e.phase IN ('acquiring','prepared') AND (i.txn_id IS NULL OR i.kind!='acquire' OR i.phase!=e.phase)) OR (i.kind='acquire' AND i.phase='published_cleanup' AND e.phase!='archived') OR (i.kind='repair' AND e.phase!='archived') OR (i.kind='acquire' AND i.phase IN ('acquiring','prepared') AND e.phase!=i.phase AND e.phase!='held'))`,
		`SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id LEFT JOIN path_claims p ON p.podcast_id=e.podcast_id AND p.episode_id=e.episode_id WHERE i.final_name IS NOT NULL AND (p.episode_id IS NULL OR p.exact_name!=i.final_name))`,
		`SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON e.podcast_id=p.podcast_id WHERE e.ordinal>=p.next_ordinal OR e.locator_source_generation>p.source_generation)`,
		`SELECT EXISTS(SELECT 1 FROM path_claims p JOIN path_claims q ON p.podcast_id=q.podcast_id AND p.stem_key=q.stem_key AND p.claim_key!=q.claim_key WHERE p.reason='owned')`,
	}
	var version int
	if q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || !supportedCatalogueVersion(version) {
		return errCatalogue
	}
	if version >= 3 {
		checks = append(checks,
			`SELECT EXISTS(SELECT 1 FROM artwork_evidence a JOIN path_claims p ON p.podcast_id=a.podcast_id AND p.claim_key=a.claim_key WHERE p.reason!='sidecar' OR p.exact_name!='cover.jpg')`,
			`SELECT EXISTS(SELECT 1 FROM podcasts p WHERE p.held_reason='deletion-in-progress' AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id))`,
			`SELECT EXISTS(SELECT 1 FROM deletion_intents d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE p.generation!=d.generation OR p.paused!=1 OR coalesce(json_extract(p.filters,'$.retired'),0)!=1 OR p.held_reason IS NOT 'deletion-in-progress' OR EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=p.podcast_id))`,
			deletionClaimInvariant(version),
			`SELECT EXISTS(SELECT 1 FROM deletion_intents d JOIN path_claims p ON p.podcast_id=d.podcast_id WHERE NOT EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.claim_key=p.claim_key))`,
			`SELECT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.phase='catalogue' AND EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.phase!='removed'))`,
		)
	}
	if version >= 4 {
		checks = append(checks,
			`SELECT EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id WHERE e.phase='archived' AND (substr(n.exact_name,-length(e.format)-1)!='.'||e.format OR NOT ((e.format='mp3' AND e.tag_status='verified') OR (e.format IS NOT NULL AND e.tag_status='passthrough' AND e.raw_sha256=e.final_sha256))))`,
			`SELECT EXISTS(SELECT 1 FROM companion_assets a JOIN episodes e ON e.episode_id=a.episode_id WHERE a.podcast_id!=e.podcast_id) OR EXISTS(SELECT 1 FROM companion_assets a JOIN companion_assets p ON p.asset_id=a.parent_id WHERE a.podcast_id!=p.podcast_id OR a.episode_id IS NOT p.episode_id OR p.kind!='chapters' OR a.kind!='chapter-art') OR EXISTS(SELECT 1 FROM companion_assets WHERE (kind='chapter-art')!=(parent_id IS NOT NULL))`,
			`SELECT EXISTS(SELECT 1 FROM repair_alternate_sources a JOIN intents i ON i.txn_id=a.txn_id WHERE i.kind<>'repair' OR i.repair_source_kind<>'upstream')`,
			`SELECT EXISTS(SELECT 1 FROM archived_alternate_sources a JOIN episodes e ON e.episode_id=a.episode_id WHERE e.phase NOT IN ('prepared','archived','held'))`,
			`SELECT EXISTS(SELECT 1 FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.phase!='archived' OR e.final_size IS NOT i.size OR e.final_sha256 IS NOT i.sha256 OR EXISTS(SELECT 1 FROM intents a WHERE a.episode_id=e.episode_id) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id))`,
			`SELECT EXISTS(SELECT 1 FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id LEFT JOIN path_claims n ON n.episode_id=e.episode_id WHERE n.reason IS NOT 'owned' OR e.phase NOT IN ('prepared','archived') OR (e.phase='archived' AND e.tag_status!='passthrough') OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id AND NOT EXISTS(SELECT 1 FROM protected_deletion_dirs pd WHERE pd.podcast_id=d.podcast_id)))`,
			`SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.kind='repair' AND i.prepared_format IS NOT NULL AND (i.prepared_format IS NOT e.format OR (i.prepared_tag_status IS NOT e.tag_status AND NOT (e.format='mp3' AND e.tag_status='verified' AND i.prepared_tag_status='passthrough' AND i.repair_mode IN ('missing-replacement','damaged-replacement') AND i.phase!='published_cleanup'))))`,
			`SELECT EXISTS(SELECT 1 FROM artwork_intents i JOIN path_claims p ON p.podcast_id=i.podcast_id AND p.claim_key=i.claim_key LEFT JOIN artwork_evidence a ON a.podcast_id=p.podcast_id AND a.claim_key=p.claim_key WHERE p.reason!='sidecar' OR p.exact_name!='cover.jpg' OR (i.phase='published_cleanup' AND (a.sha256 IS NOT i.sha256 OR a.size IS NOT i.size)) OR (i.phase!='published_cleanup' AND a.sha256 IS NOT NULL) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=i.podcast_id))`,
			`SELECT EXISTS(SELECT 1 FROM rss_grants GROUP BY podcast_id HAVING count(*)>8)`,
			`SELECT EXISTS(SELECT 1 FROM capacity_revalidations v JOIN episodes e ON e.episode_id=v.episode_id WHERE e.podcast_id!=v.podcast_id)`,
			`SELECT EXISTS(SELECT 1 FROM capacity_revalidations GROUP BY podcast_id HAVING count(*)>10000)`,
		)
	}
	if version >= 4 && version < 18 {
		checks = append(checks, `SELECT (SELECT count(*) FROM rss_grants)>128`)
	}
	if version >= 5 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_verifications v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE a.state!='retained' OR a.sha256 IS NOT v.baseline_sha256 OR julianday(v.checked_at) IS NULL)`)
	}
	if version >= 6 {
		checks = append(checks,
			`SELECT EXISTS(SELECT 1 FROM companion_declarations d LEFT JOIN episodes e ON e.episode_id=d.episode_id LEFT JOIN companion_assets p ON p.asset_id=d.parent_id WHERE (d.episode_id IS NOT NULL AND e.podcast_id IS NOT d.podcast_id) OR (d.parent_id IS NOT NULL AND (p.podcast_id IS NOT d.podcast_id OR p.episode_id IS NOT d.episode_id OR p.kind!='chapters')) OR (d.current_id IS NULL AND NOT EXISTS(SELECT 1 FROM companion_assets a WHERE a.asset_id=d.declaration_id AND a.state='pending')) OR (d.current_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM companion_versions v WHERE v.declaration_id=d.declaration_id AND v.asset_id=d.current_id)))`,
			`SELECT EXISTS(SELECT 1 FROM companion_versions v JOIN companion_declarations d ON d.declaration_id=v.declaration_id JOIN companion_assets a ON a.asset_id=v.asset_id WHERE a.state!='retained' OR a.podcast_id!=d.podcast_id OR a.episode_id IS NOT d.episode_id OR a.kind!=d.kind OR a.mime!=d.mime OR a.language!=d.language OR a.parent_id IS NOT d.parent_id)`,
		)
	}
	if version >= 7 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_overflow o JOIN episodes e ON e.episode_id=o.episode_id JOIN podcasts p ON p.podcast_id=o.podcast_id WHERE e.podcast_id!=o.podcast_id OR o.source_generation>p.source_generation)`)
	}
	if version >= 8 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id JOIN deletion_intents d ON d.podcast_id=a.podcast_id WHERE NOT EXISTS(SELECT 1 FROM deletion_files df WHERE df.podcast_id=d.podcast_id AND df.exact_name='companion-'||a.asset_id||'.asset') OR NOT EXISTS(SELECT 1 FROM protected_deletion_dirs pd WHERE pd.podcast_id=d.podcast_id))`, `SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.state!='retained' OR length(a.body)!=0 OR EXISTS(SELECT 1 FROM companion_verifications v WHERE v.asset_id=f.asset_id))`, `SELECT EXISTS(SELECT 1 FROM companion_assets a WHERE a.state='retained' AND length(a.body)=0 AND a.sha256!='e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855' AND NOT EXISTS(SELECT 1 FROM companion_files f WHERE f.asset_id=a.asset_id))`, `SELECT EXISTS(SELECT 1 FROM companion_file_intents i JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE d.podcast_id!=i.podcast_id OR EXISTS(SELECT 1 FROM deletion_intents di WHERE di.podcast_id=i.podcast_id))`, `SELECT EXISTS(SELECT 1 FROM companion_file_observations v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE julianday(v.checked_at) IS NULL OR (v.status='verified' AND v.observed_sha256 IS NOT a.sha256))`)
	}
	if version >= 9 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_blob_repair_previews v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE a.podcast_id!=v.podcast_id OR a.state!='retained' OR a.sha256!=v.expected_sha256 OR julianday(v.expires_at) IS NULL OR EXISTS(SELECT 1 FROM companion_files f WHERE f.asset_id=a.asset_id))`, `SELECT EXISTS(SELECT 1 FROM companion_blob_repair_history h JOIN companion_assets a ON a.asset_id=h.asset_id WHERE a.sha256!=h.expected_sha256 OR a.state!='retained' OR julianday(h.repaired_at) IS NULL)`)
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_file_repairs v JOIN companion_assets a ON a.asset_id=v.asset_id JOIN companion_files f ON f.asset_id=v.asset_id WHERE a.podcast_id!=v.podcast_id OR a.state!='retained' OR a.sha256!=v.expected_sha256 OR f.size!=v.size OR (v.phase!='receiving' AND julianday(v.expires_at) IS NULL) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=v.podcast_id))`, `SELECT EXISTS(SELECT 1 FROM companion_file_repair_history h JOIN companion_assets a ON a.asset_id=h.asset_id JOIN companion_files f ON f.asset_id=h.asset_id WHERE a.sha256!=h.expected_sha256 OR f.size!=h.size OR julianday(h.repaired_at) IS NULL)`)

	}
	if version >= 10 {
		checks = append(checks,
			`SELECT EXISTS(SELECT 1 FROM wavpack_correction_bindings b JOIN companion_declarations d ON d.declaration_id=b.declaration_id WHERE d.kind!='wavpack-correction' OR d.episode_id IS NULL OR b.source_generation>d.source_generation OR b.base_locator=d.locator)`,
			`SELECT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.kind='wavpack-correction' AND (d.episode_id IS NULL OR d.mime!='audio/x-wavpack-correction' OR NOT EXISTS(SELECT 1 FROM wavpack_correction_bindings b WHERE b.declaration_id=d.declaration_id AND b.source_generation=d.source_generation)))`,
			`SELECT EXISTS(SELECT 1 FROM wavpack_correction_proofs w JOIN companion_assets a ON a.asset_id=w.asset_id WHERE a.kind!='wavpack-correction' OR a.state!='retained') OR EXISTS(SELECT 1 FROM companion_assets a WHERE a.kind='wavpack-correction' AND a.state='retained' AND NOT EXISTS(SELECT 1 FROM wavpack_correction_proofs w WHERE w.asset_id=a.asset_id))`)
	}
	if version >= 11 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_representation_mimes m JOIN companion_assets a ON a.asset_id=m.asset_id WHERE a.kind!='transcript' OR a.state!='retained')`, `SELECT EXISTS(SELECT 1 FROM companion_intent_mimes m JOIN companion_file_intents i ON i.podcast_id=m.podcast_id JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE d.kind!='transcript')`)
	}
	if version >= 15 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM companion_caption_declarations c JOIN companion_declarations d ON d.declaration_id=c.declaration_id WHERE d.kind!='transcript')`)
	}
	if version >= 16 {
		checks = append(checks, `SELECT EXISTS(SELECT 1 FROM show_artwork_roles r JOIN podcasts p ON p.podcast_id=r.podcast_id LEFT JOIN companion_declarations d ON d.declaration_id=r.declaration_id WHERE r.source_generation>p.source_generation OR r.last_generation>p.generation OR (r.declaration_id IS NOT NULL AND (d.podcast_id!=r.podcast_id OR d.kind!='artwork' OR d.episode_id IS NOT NULL OR d.parent_id IS NOT NULL)))`, `SELECT EXISTS(SELECT 1 FROM show_artwork_roles GROUP BY podcast_id HAVING count(DISTINCT role)!=2 OR max(CASE WHEN role='rss' THEN last_generation END)!=max(CASE WHEN role='itunes' THEN last_generation END))`)
	}
	for _, query := range checks {
		var bad bool
		if err := q.QueryRowContext(ctx, query).Scan(&bad); err != nil || bad {
			return errCatalogue
		}
	}
	return nil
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
		if rows.Scan(&a, &b, &d, &s) != nil || enc.Encode([]any{a, b, d, s}) != nil {
			return "", errCatalogue
		}
	}
	if rows.Err() != nil || rows.Close() != nil {
		return "", errCatalogue
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Compare the actual schema with the executable migration, not a hash stored
// in the potentially corrupt DB. This also detects missing triggers/indexes.
func supportedCatalogueVersion(version int) bool { return version >= 2 && version <= catalogueVersion }

// Only the expected schema, built from embedded executable migrations, is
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
	if _, err = db.ExecContext(ctx, catalogueMigration); err != nil {
		return "", errCatalogue
	}
	if version >= 3 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV3); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 4 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV4); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 5 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV5); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 6 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV6); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 7 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV7); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 8 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV8); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 9 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV9); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 10 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV10); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 11 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV11); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 12 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV12); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 13 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV13); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 14 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV14); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 15 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV15); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 16 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV16); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 17 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV17); err != nil {
			return "", errCatalogue
		}
	}
	if version >= 18 {
		if _, err = db.ExecContext(ctx, catalogueMigrationV18); err != nil {
			return "", errCatalogue
		}
	}
	return schemaDigest(ctx, db)
}

func (c *catalogue) validate(ctx context.Context, allowPending bool) error {
	return c.read(ctx, func(conn *sql.Conn) error { return validateCatalogueQuery(ctx, conn, c.archiveID, allowPending, false) })
}
func validateCatalogueQuery(ctx context.Context, conn catalogueQuery, archiveID string, allowPending, full bool) error {
	var version int
	var id, state string
	if conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || !supportedCatalogueVersion(version) {
		return errCatalogue
	}
	got, err := schemaDigest(ctx, conn)
	if err != nil {
		return err
	}
	want, err := expectedSchemaDigest(ctx, version)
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
	if err := checkCatalogueInvariants(ctx, conn); err != nil {
		return err
	}
	if version >= 17 {
		if e := validateAdminLabels(ctx, conn); e != nil {
			return e
		}
	}
	if version >= 13 {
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
	}
	if full && version >= 4 {
		query := `SELECT body,sha256 FROM companion_assets WHERE state='retained'`
		if version >= 8 {
			query += ` AND NOT EXISTS(SELECT 1 FROM companion_files f WHERE f.asset_id=companion_assets.asset_id)`
		}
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
		if e := checkBodies(query); e != nil {
			return e
		}
		if version >= 9 {
			return checkBodies(`SELECT candidate,expected_sha256 FROM companion_blob_repair_previews`)
		}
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

func deletionClaimInvariant(version int) string {
	query := `SELECT EXISTS(SELECT 1 FROM deletion_files f LEFT JOIN path_claims p ON p.podcast_id=f.podcast_id AND p.claim_key=f.claim_key LEFT JOIN episodes e ON e.episode_id=f.episode_id LEFT JOIN artwork_evidence a ON a.podcast_id=f.podcast_id AND a.claim_key=f.claim_key WHERE p.claim_key IS NULL OR p.exact_name!=f.exact_name OR p.episode_id IS NOT f.episode_id OR (f.episode_id IS NOT NULL AND (p.reason!='owned' OR e.phase!='archived' OR e.final_sha256 IS NOT f.sha256 OR e.final_size IS NOT f.size)) OR (f.episode_id IS NULL AND (p.reason!='sidecar' OR a.sha256 IS NOT f.sha256 OR a.size IS NOT f.size)))`
	if version < 8 {
		return query
	}
	query = strings.Replace(query, " WHERE p.claim_key IS NULL OR", " WHERE NOT EXISTS(SELECT 1 FROM companion_files cf JOIN companion_assets ca ON ca.asset_id=cf.asset_id WHERE ca.podcast_id=f.podcast_id AND f.exact_name='companion-'||ca.asset_id||'.asset' AND f.claim_key=f.exact_name AND f.episode_id IS NULL AND f.sha256=ca.sha256 AND f.size=cf.size) AND (p.claim_key IS NULL OR", 1)
	return query + ")"
}
