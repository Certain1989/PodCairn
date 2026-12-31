package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	settingsName              = "settings.sqlite"
	settingsVersion           = 3
	settingsApplicationID     = 0x50435331 // PCS1
	settingsMaxBytes          = 1 << 20
	settingsJournalMaxBytes   = 2 << 20
	settingsWriteHeadroom     = 4 << 20
	settingsSchemaFingerprint = "f9e918bd8fa19416ce1874bb20b8ea12c1b375c1eb6be4f64a36766c97ada18c"
)

var (
	errLocalSettings     = errors.New("local settings unavailable or invalid")
	errSettingsVersion   = errors.New("unsupported local settings version; use a compatible writer")
	errSettingsUncertain = errors.New("local settings recovery required; reopen before mutation")
	errSettingsConflict  = errors.New("The settings changed in the meantime. Reload the page before saving.")
)

// Schema names and SQL constraints are derived only from the fixed field
// definition, never a request or data from disk. The format is independently
// versioned; freeze this definition before admitting a future version.
func (f preferenceField) column() string { return strings.ToLower(f.name) }

func (f preferenceField) columnDDL() string {
	name := f.column()
	if f.text != nil {
		return name + " TEXT CHECK(" + name + " IN ('text','json'))"
	}
	if f.boolean != nil {
		return name + " INTEGER CHECK(" + name + " IN (0,1))"
	}
	// Operator-adjustable ranges are policy, validated on save and load; the
	// stored format records only the type so a range change needs no migration.
	return name + " INTEGER CHECK(" + name + ">=0)"
}

func settingsSchema() string {
	p := defaultLocalPreferences()
	columns := []string{
		"singleton INTEGER PRIMARY KEY CHECK(singleton=1)",
		"archive_id TEXT NOT NULL CHECK(length(archive_id)=32 AND archive_id NOT GLOB '*[^0-9a-f]*')",
		"revision TEXT NOT NULL CHECK(length(revision)=32 AND revision NOT GLOB '*[^0-9a-f]*')",
	}
	for _, f := range p.fields() {
		columns = append(columns, f.columnDDL())
	}
	return "CREATE TABLE preferences(" + strings.Join(columns, ",") + ") STRICT"
}

func (f preferenceField) sqlValue() any {
	switch {
	case f.duration != nil:
		return int64(*f.duration)
	case f.boolean != nil:
		if *f.boolean {
			return int64(1)
		}
		return int64(0)
	case f.text != nil:
		return *f.text
	case f.budget != nil:
		return int64(*f.budget)
	default:
		return *f.wide
	}
}

func (f preferenceField) fromSQL(value any) error {
	if f.text != nil {
		raw, ok := value.(string)
		if !ok {
			return errLocalSettings
		}
		return f.set(raw)
	}
	n, ok := value.(int64)
	if !ok {
		return errLocalSettings
	}
	if f.boolean != nil {
		if n != 0 && n != 1 {
			return errLocalSettings
		}
		return f.set(strconv.FormatBool(n == 1))
	}
	if f.duration != nil {
		if n == 0 && f.allowOff {
			return f.set("off")
		}
		return f.set(time.Duration(n).String())
	}
	return f.set(strconv.FormatInt(n, 10))
}

func settingsSchemaHash(schema string) string {
	hash := sha256.Sum256([]byte(schema))
	return hex.EncodeToString(hash[:])
}

// The saved record is a bounded transient representation of the nullable typed
// columns; no active configuration or environment override is stored here.
type settingsRecord struct {
	revision string
	saved    preferenceValues
}

// Each operation checks the file and uses one checked SQLite connection. The
// archive writer owns the root and its lock for the entire handle lifetime.
type settingsStore struct {
	mu                 sync.Mutex
	dir, file          *os.File
	db                 *sql.DB
	id                 string
	readOnly, poisoned bool
	recovering         bool
}

func settingsFileSafe(f *os.File, limit int64) bool {
	st, err := f.Stat()
	return err == nil && privateRegular(f) && st.Size() <= limit
}

func settingsHeaderOK(f *os.File) bool { return settingsHeaderVersionOK(f, settingsVersion) }

// Recognize the format identity independently of the current size and journal
// limits. An older reader cannot decide that an unfamiliar version is corrupt
// merely because it exceeds those limits.
func settingsVersionFromHeader(header []byte) (uint32, bool) {
	if len(header) < 72 || string(header[:16]) != "SQLite format 3\x00" || binary.BigEndian.Uint32(header[68:72]) != settingsApplicationID {
		return 0, false
	}
	return binary.BigEndian.Uint32(header[60:64]), true
}

func settingsFileVersion(f *os.File) (uint32, bool) {
	var header [72]byte
	if _, err := f.ReadAt(header[:], 0); err != nil {
		return 0, false
	}
	return settingsVersionFromHeader(header[:])
}

func settingsHeaderVersionOK(f *os.File, version int) bool {
	if !settingsFileSafe(f, settingsMaxBytes) || !catalogueHeaderOK(f) {
		return false
	}
	found, known := settingsFileVersion(f)
	return known && found == uint32(version)
}

func settingsJournalSafe(dir *os.File, readOnly bool) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if pathExistsAt(dir, settingsName+suffix) {
			return false
		}
	}
	f, err := openRegularAt(dir, settingsName+"-journal", unix.O_RDONLY, 0)
	if errors.Is(err, unix.ENOENT) {
		return true
	}
	if err != nil {
		return false
	}
	ok := !readOnly && settingsFileSafe(f, settingsJournalMaxBytes)
	return f.Close() == nil && ok
}

func (s *settingsStore) checkFile() error { return s.checkFileVersion(settingsVersion) }

func (s *settingsStore) checkFileVersion(version int) error {
	if !ownedPrivateDir(s.dir) || !settingsJournalSafe(s.dir, !s.recovering) {
		return errLocalSettings
	}
	f, err := openRegularAt(s.dir, settingsName, unix.O_RDONLY, 0)
	if err != nil {
		return errLocalSettings
	}
	a, ae := f.Stat()
	b, be := s.file.Stat()
	ok := ae == nil && be == nil && os.SameFile(a, b) && settingsHeaderVersionOK(f, version)
	if f.Close() != nil || !ok {
		return errLocalSettings
	}
	return nil
}

func openSettingsStore(ctx context.Context, dir *os.File, id string, readOnly bool) (*settingsStore, error) {
	return openSettingsStoreWithOverrides(ctx, dir, id, readOnly, nil)
}

const settingsRecoveryScratch = "settings-recovery-check"

func openSettingsStoreWithOverrides(ctx context.Context, dir *os.File, id string, readOnly bool, overrides preferenceValues) (*settingsStore, error) {
	return openAdmittedSettingsStore(ctx, dir, id, readOnly, overrides, nil)
}

// Admission sees the verified recovered record before the authoritative store
// is changed. The caller retains both archive locks throughout.
func openAdmittedSettingsStore(ctx context.Context, dir *os.File, id string, readOnly bool, overrides preferenceValues, admit func(settingsRecord) error) (*settingsStore, error) {
	if pathExistsAt(dir, settingsRecoveryScratch) {
		return nil, errSettingsUncertain
	}
	if !validRootBinding(id) || !ownedPrivateDir(dir) || !settingsJournalSafe(dir, readOnly) {
		return nil, errLocalSettings
	}
	if pathExistsAt(dir, settingsName+"-journal") {
		return recoverSettingsStore(ctx, dir, id, overrides, admit)
	}
	s, err := openSettingsStoreFile(ctx, dir, id, readOnly, false)
	if err != nil || admit == nil {
		return s, err
	}
	record, err := s.read(ctx)
	if err == nil {
		err = admit(record)
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func openSettingsStoreFile(ctx context.Context, dir *os.File, id string, readOnly, recovering bool) (*settingsStore, error) {
	if !validRootBinding(id) || !ownedPrivateDir(dir) || !settingsJournalSafe(dir, readOnly) {
		return nil, errLocalSettings
	}
	mode, flags := "rw", unix.O_RDWR
	if readOnly {
		mode, flags = "ro", unix.O_RDONLY
	}
	f, err := openRegularAt(dir, settingsName, flags, 0)
	if err != nil {
		return nil, errLocalSettings
	}
	if !settingsHeaderOK(f) {
		refusal := errLocalSettings
		if privateRegular(f) {
			if version, known := settingsFileVersion(f); known && version != settingsVersion {
				refusal = errSettingsVersion
			}
		}
		f.Close()
		return nil, refusal
	}
	db, err := cataloguePoolMode(filepath.Join(anchorDir(dir), settingsName), mode)
	if err != nil {
		f.Close()
		return nil, errLocalSettings
	}
	s := &settingsStore{dir: dir, file: f, db: db, id: id, readOnly: readOnly, recovering: recovering}
	if _, err = s.read(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Creation is exclusive and is used only inside an explicit provisioning or
// restore boundary. A failed initialization leaves evidence, never a retry
// that silently adopts a partial file.
func initSettingsStore(ctx context.Context, dir *os.File, id string) (*settingsStore, error) {
	if !validRootBinding(id) || !ownedPrivateDir(dir) || !settingsJournalSafe(dir, true) {
		return nil, errLocalSettings
	}
	release, err := reserveEssentialDisk(dir, settingsWriteHeadroom)
	if err != nil {
		return nil, err
	}
	defer release()
	f, err := openRegularAt(dir, settingsName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, errLocalSettings
	}
	defer f.Close()
	if f.Sync() != nil || dir.Sync() != nil {
		return nil, errSettingsUncertain
	}
	db, err := cataloguePool(filepath.Join(anchorDir(dir), settingsName))
	if err != nil {
		return nil, errLocalSettings
	}
	conn, err := checkedCatalogueConn(ctx, db)
	if err != nil {
		db.Close()
		return nil, errLocalSettings
	}
	rev, err := randomName("")
	if err == nil {
		var tx *sql.Tx
		tx, err = conn.BeginTx(context.WithoutCancel(ctx), nil)
		if err == nil {
			ddl := fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=%d; %s", settingsApplicationID, settingsVersion, settingsSchema())
			_, err = tx.ExecContext(ctx, ddl)
			if err == nil {
				_, err = tx.ExecContext(ctx, "INSERT INTO preferences(singleton,archive_id,revision) VALUES(1,?,?)", id, rev)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				err = errors.Join(err, tx.Rollback())
			}
		}
	}
	if errors.Join(err, conn.Close(), db.Close(), f.Sync(), dir.Sync()) != nil {
		return nil, errSettingsUncertain
	}
	return openSettingsStore(ctx, dir, id, false)
}

func (s *settingsStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := errors.Join(s.db.Close(), s.file.Close())
	s.db = nil
	return err
}

// copyTo writes an exact private copy. All writers in this process use the same
// mutex and other processes are excluded by the archive lock, so the closed
// file is a complete database while the mutex is held.
func (s *settingsStore) copyTo(dir *os.File, output func(*os.File, string, func(io.Writer) error) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil || s.poisoned || pathExistsAt(s.dir, settingsName+"-journal") || s.checkFile() != nil {
		return errSettingsUncertain
	}
	data, err := privateInput(s.dir, settingsName, settingsMaxBytes)
	if err != nil {
		return err
	}
	return output(dir, settingsName, func(w io.Writer) error { _, err := w.Write(data); return err })
}

func (s *settingsStore) connection(ctx context.Context) (*sql.Conn, error) {
	if s.db == nil || s.poisoned {
		return nil, errSettingsUncertain
	}
	if s.checkFile() != nil {
		return nil, errLocalSettings
	}
	conn, err := checkedCatalogueConn(ctx, s.db)
	if err != nil {
		return nil, errLocalSettings
	}
	// Fixed small store: even an unexpectedly large future SQL write cannot
	// expand beyond this independent bound.
	var pageSize, maxPages int
	if conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize) != nil || pageSize <= 0 || pageSize > settingsMaxBytes || conn.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", settingsMaxBytes/pageSize)).Scan(&maxPages) != nil || maxPages > settingsMaxBytes/pageSize {
		conn.Close()
		return nil, errLocalSettings
	}
	return conn, nil
}

func readSettingsRecord(ctx context.Context, q catalogueQuery, id string) (settingsRecord, error) {
	var record settingsRecord
	var app, version int
	var schema, result string
	if q.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != settingsApplicationID || q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || version != settingsVersion {
		return record, errLocalSettings
	}
	// The schema consists of exactly one user object and no implicit indexes.
	// Compare SQLite's stored DDL to the executable definition, not to an on-disk hash.
	var count int
	if q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count) != nil || count != 1 || q.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name='preferences' AND tbl_name='preferences'").Scan(&schema) != nil || schema != settingsSchema() || settingsSchemaHash(schema) != settingsSchemaFingerprint || q.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result) != nil || result != "ok" {
		return record, errLocalSettings
	}
	p := defaultLocalPreferences()
	fields := p.fields()
	columns := []string{"singleton", "archive_id", "revision"}
	for _, f := range fields {
		columns = append(columns, f.column())
	}
	rows, err := q.QueryContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM preferences LIMIT 2")
	if err != nil {
		return record, errLocalSettings
	}
	defer rows.Close()
	var singleton int
	var binding string
	values := make([]any, len(fields))
	destinations := []any{&singleton, &binding, &record.revision}
	for i := range values {
		destinations = append(destinations, &values[i])
	}
	if !rows.Next() || rows.Scan(destinations...) != nil || singleton != 1 || binding != id || !validRootBinding(record.revision) || rows.Next() || rows.Err() != nil || rows.Close() != nil {
		return settingsRecord{}, errLocalSettings
	}
	record.saved = make(preferenceValues)
	for i, value := range values {
		if value == nil {
			continue
		}
		if fields[i].fromSQL(value) != nil {
			return settingsRecord{}, errLocalSettings
		}
		record.saved[fields[i].name] = fields[i].value()
	}
	if _, _, err = resolveLocalPreferences(record.saved, nil); err != nil {
		return settingsRecord{}, errLocalSettings
	}
	return record, nil
}

func (s *settingsStore) read(ctx context.Context) (settingsRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, err := s.connection(ctx)
	if err != nil {
		return settingsRecord{}, err
	}
	record, err := readSettingsRecord(ctx, conn, s.id)
	if errors.Join(err, conn.Close(), s.checkFile()) != nil {
		return settingsRecord{}, errLocalSettings
	}
	return record, nil
}

// Validate the exact candidate without mutating either SQLite store.
func validateSettingsPatch(current settingsRecord, expected string, patch map[string]*string, overrides preferenceValues) (preferenceValues, localPreferences, error) {
	if expected != current.revision {
		return nil, localPreferences{}, errSettingsConflict
	}
	next := maps.Clone(current.saved)
	known := defaultLocalPreferences().values()
	for name, value := range patch {
		if _, ok := known[name]; !ok {
			return nil, localPreferences{}, errors.New("unknown preference field")
		}
		if _, locked := overrides[name]; locked {
			return nil, localPreferences{}, lockedSetting(name)
		}
		if value == nil {
			delete(next, name)
		} else {
			next[name] = *value
		}
	}
	fallback, _, err := resolveLocalPreferences(next, overrides)
	if err != nil {
		return nil, localPreferences{}, err
	}
	// Canonicalize textual representations without materializing absent fields.
	canonical := fallback.values()
	for name := range next {
		next[name] = canonical[name]
	}
	return next, fallback, nil
}

// change is one transaction. If the request ends, that takes effect in the
// statements, and for the last time right before the commit, as in the catalogue.
// Only what may have been saved without anybody knowing needs a new start.
func (s *settingsStore) change(ctx context.Context, conn *sql.Conn, fn func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	if err = fn(tx); err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) && !noTransaction(conn) {
			s.poisoned = true
		}
		return err
	}
	if err = tx.Commit(); err != nil {
		s.poisoned = true
	}
	return err
}

// A nil patch value resets one saved field. Environment-locked fields cannot
// be modified, and validation of both complete vectors precedes every write.
func (s *settingsStore) save(ctx context.Context, expected string, patch map[string]*string, overrides preferenceValues) (settingsRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnly {
		return settingsRecord{}, errLocalSettings
	}
	conn, err := s.connection(ctx)
	if err != nil {
		return settingsRecord{}, err
	}
	defer conn.Close()
	current, err := readSettingsRecord(ctx, conn, s.id)
	if err != nil {
		return settingsRecord{}, err
	}
	next, fallback, err := validateSettingsPatch(current, expected, patch, overrides)
	if err != nil {
		return settingsRecord{}, err
	}
	if maps.Equal(current.saved, next) {
		return current, nil
	}
	release, err := reserveEssentialDisk(s.dir, settingsWriteHeadroom)
	if err != nil {
		return settingsRecord{}, err
	}
	defer release()
	rev, err := randomName("")
	if err != nil {
		return settingsRecord{}, errLocalSettings
	}
	args := []any{rev}
	assignments := []string{"revision=?"}
	for _, f := range fallback.fields() {
		assignments = append(assignments, f.column()+"=?")
		var value any
		if _, ok := next[f.name]; ok {
			value = f.sqlValue()
		}
		args = append(args, value)
	}
	args = append(args, s.id, expected)
	if err = s.change(ctx, conn, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE preferences SET "+strings.Join(assignments, ",")+" WHERE singleton=1 AND archive_id=? AND revision=?", args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errSettingsConflict
		}
		return nil
	}); err != nil {
		if s.poisoned {
			return settingsRecord{}, errSettingsUncertain
		}
		return settingsRecord{}, errLocalSettings
	}
	ctx = context.WithoutCancel(ctx) // it is saved
	committed, readErr := readSettingsRecord(ctx, conn, s.id)
	if errors.Join(readErr, conn.Close(), s.checkFile(), s.dir.Sync()) != nil || committed.revision != rev || !maps.Equal(committed.saved, next) {
		s.poisoned = true
		return settingsRecord{}, errSettingsUncertain
	}
	return committed, nil
}
