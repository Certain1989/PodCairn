package qualification

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
	"modernc.org/sqlite"
)

// SQLite primary result codes (extended result codes have the same low byte).
const (
	busy       = 5
	ioerr      = 10
	full       = 13
	constraint = 19
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func code(t *testing.T, err error, want int) {
	t.Helper()
	var se *sqlite.Error
	if !errors.As(err, &se) || se.Code()&255 != want {
		t.Fatalf("want SQLite primary code %d, got %v", want, err)
	}
	t.Logf("SQLite extended code=%d: %v", se.Code(), err)
}

func open(t *testing.T, path, mode string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)", "foreign_keys(ON)", "journal_mode(DELETE)", "synchronous(EXTRA)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	must(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func conn(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	c, err := db.Conn(context.Background())
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func checkSettings(t *testing.T, c *sql.Conn) {
	t.Helper()
	for k, want := range map[string]string{"foreign_keys": "1", "journal_mode": "delete", "synchronous": "3", "busy_timeout": "5000"} {
		var got string
		must(t, c.QueryRowContext(context.Background(), "PRAGMA "+k).Scan(&got))
		if got != want {
			t.Fatalf("PRAGMA %s=%q, want %q", k, got, want)
		}
	}
}

func exec(t *testing.T, c *sql.Conn, query string, args ...any) {
	t.Helper()
	_, err := c.ExecContext(context.Background(), query, args...)
	must(t, err)
}

func count(t *testing.T, c *sql.Conn, table string, want int) {
	t.Helper()
	var got int
	must(t, c.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&got))
	if got != want {
		t.Fatalf("%s count=%d want %d", table, got, want)
	}
}

func discard(t *testing.T, c *sql.Conn) {
	t.Helper()
	err := c.Raw(func(any) error { return driver.ErrBadConn })
	if !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("discard result=%v", err)
	}
	if err = c.PingContext(context.Background()); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("discarded physical connection still available: %v", err)
	}
}

func seed(t *testing.T) (string, *sql.DB) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "probe.sqlite")
	db := open(t, p, "rwc")
	c := conn(t, db)
	checkSettings(t, c)
	exec(t, c, "CREATE TABLE parent(id INTEGER PRIMARY KEY, payload BLOB UNIQUE)")
	exec(t, c, "CREATE TABLE child(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)")
	exec(t, c, "INSERT INTO parent VALUES(1, 'initial')")
	must(t, c.Close())
	must(t, db.Close())
	return p, open(t, p, "rw")
}

func TestReconnectConstraintsBackup(t *testing.T) {
	p, db := seed(t)
	c := conn(t, db)
	checkSettings(t, c)
	var version, source string
	must(t, c.QueryRowContext(context.Background(), "SELECT sqlite_version(), sqlite_source_id()").Scan(&version, &source))
	t.Logf("SQLite version=%s source=%s", version, source)
	rows, err := c.QueryContext(context.Background(), "PRAGMA compile_options")
	must(t, err)
	for rows.Next() {
		var option string
		must(t, rows.Scan(&option))
		t.Log(option)
	}
	must(t, rows.Err())
	must(t, rows.Close())
	_, err = c.ExecContext(context.Background(), "INSERT INTO parent VALUES(2,'initial')")
	code(t, err, constraint)
	before := db.Stats().MaxIdleClosed
	must(t, c.Close())
	if db.Stats().MaxIdleClosed <= before {
		t.Fatal("connection was not physically closed")
	}
	c = conn(t, db)
	checkSettings(t, c)
	count(t, c, "parent", 1)
	backup := filepath.Join(filepath.Dir(p), "backup.sqlite")
	exec(t, c, "VACUUM INTO ?", backup)
	must(t, c.Close())
	restored := open(t, backup, "rw")
	r := conn(t, restored)
	checkSettings(t, r)
	count(t, r, "parent", 1)
	count(t, r, "child", 0)
	var check string
	must(t, r.QueryRowContext(context.Background(), "PRAGMA integrity_check").Scan(&check))
	if check != "ok" {
		t.Fatal(check)
	}
	fk, err := r.QueryContext(context.Background(), "PRAGMA foreign_key_check")
	must(t, err)
	if fk.Next() {
		t.Fatal("foreign key violation in backup")
	}
	must(t, fk.Err())
	must(t, fk.Close())
}

func TestFailedCommitDiscard(t *testing.T) {
	_, db := seed(t)
	c := conn(t, db)
	ctx := context.Background()
	tx, err := c.BeginTx(ctx, nil)
	must(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO child VALUES(1,999)")
	must(t, err)
	code(t, tx.Commit(), constraint)
	discard(t, c)
	c = conn(t, db)
	checkSettings(t, c)
	count(t, c, "child", 0)
	count(t, c, "parent", 1)
}

func TestBusyCommitDiscard(t *testing.T) {
	p, db := seed(t)
	writer := conn(t, db)
	readerDB := open(t, p, "rw")
	reader := conn(t, readerDB)
	checkSettings(t, reader)
	ctx := context.Background()
	rtx, err := reader.BeginTx(ctx, nil)
	must(t, err)
	defer rtx.Rollback()
	var n int
	must(t, rtx.QueryRowContext(ctx, "SELECT count(*) FROM parent").Scan(&n))
	wtx, err := writer.BeginTx(ctx, nil)
	must(t, err)
	_, err = wtx.ExecContext(ctx, "INSERT INTO parent VALUES(2,'busy')")
	must(t, err)
	start := time.Now()
	code(t, wtx.Commit(), busy)
	t.Logf("busy commit returned in %s", time.Since(start))
	discard(t, writer)
	must(t, rtx.Rollback())
	c := conn(t, db)
	checkSettings(t, c)
	count(t, c, "parent", 1)
}

func TestFullAndCancellation(t *testing.T) {
	_, db := seed(t)
	c := conn(t, db)
	ctx := context.Background()
	var pages int
	must(t, c.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
	exec(t, c, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
	_, err := c.ExecContext(ctx, "INSERT INTO parent VALUES(2,zeroblob(1048576))")
	code(t, err, full)
	discard(t, c)
	c = conn(t, db)
	checkSettings(t, c)
	count(t, c, "parent", 1)
	deadline, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	var sum int64
	err = c.QueryRowContext(deadline, "WITH RECURSIVE n(x) AS (VALUES(0) UNION ALL SELECT x+1 FROM n WHERE x<1000000000) SELECT sum(x) FROM n").Scan(&sum)
	if err == nil || deadline.Err() == nil {
		t.Fatalf("cancellation not observed: %v", err)
	}
	t.Logf("cancel returned: %v", err)
	discard(t, c)
	c = conn(t, db)
	checkSettings(t, c)
	count(t, c, "parent", 1)
}

func TestJournalDeletionIOError(t *testing.T) {
	p, db := seed(t)
	c := conn(t, db)
	ctx := context.Background()
	tx, err := c.BeginTx(ctx, nil)
	must(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO parent VALUES(2,'uncertain')")
	must(t, err)
	// Disposable synthetic filesystem fault. Keep the original journal bytes;
	// force xDelete to fail by replacing its pathname with a directory.
	journal := p + "-journal"
	must(t, os.Rename(journal, journal+".saved"))
	must(t, os.Mkdir(journal, 0700))
	commitErr := tx.Commit()
	code(t, commitErr, ioerr)
	discard(t, c)
	must(t, db.Close())
	// This is a synthetic single-writer harness, not production scheduling.
	// The uncertain commit permanently closes the writer for this run.
	held := commitErr != nil
	errHeld := errors.New("uncertain commit: write hold")
	write := func() error {
		if held {
			return errHeld
		}
		_, err := db.ExecContext(ctx, "INSERT INTO parent VALUES(3,'forbidden')")
		return err
	}
	saved, err := os.ReadFile(journal + ".saved")
	must(t, err)
	damaged, err := os.ReadFile(p)
	must(t, err)
	if len(saved) == 0 || len(damaged) == 0 {
		t.Fatal("missing fault evidence")
	}
	if !errors.Is(write(), errHeld) {
		t.Fatal("uncertain writer did not reject mutation")
	}
	// No repair or subsequent write: inspect using a separately opened
	// read-only connection without journal-mode changes.
	u := url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro"}
	reopened, err := sql.Open("sqlite", u.String())
	must(t, err)
	defer reopened.Close()
	var n int
	err = reopened.QueryRowContext(ctx, "SELECT count(*) FROM parent").Scan(&n)
	code(t, err, ioerr)
	must(t, reopened.Close())
	after, err := os.ReadFile(p)
	must(t, err)
	afterJournal, err := os.ReadFile(journal + ".saved")
	must(t, err)
	if !bytes.Equal(after, damaged) || !bytes.Equal(afterJournal, saved) {
		t.Fatal("held database or saved journal changed")
	}
	// Restore the original journal only on a separate disposable copy.
	recovery := filepath.Join(t.TempDir(), "recovery.sqlite")
	must(t, os.WriteFile(recovery, damaged, 0600))
	must(t, os.WriteFile(recovery+"-journal", saved, 0600))
	recovered := open(t, recovery, "rw")
	r := conn(t, recovered)
	checkSettings(t, r)
	var integrity string
	must(t, r.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity))
	if integrity != "ok" {
		t.Fatal(integrity)
	}
	count(t, r, "parent", 1)
	if !errors.Is(write(), errHeld) {
		t.Fatal("copy recovery released original writer")
	}
	t.Log("uncertain original held; disposable journal recovery verified")
}

func TestArgon2id(t *testing.T) {
	// Independent fixed test vector and provisional bounded parameters, not
	// authentication implementation or a production password.
	password := []byte("podcairn synthetic password")
	salt := []byte("0123456789abcdef")
	want, err := hex.DecodeString("ceaa8457ea8a117859dbfb18bbd1f48ac82649a2f90ab96e0f30efe19830ba85")
	must(t, err)
	hash := func(p []byte) []byte { return argon2.IDKey(p, salt, 3, 64*1024, 2, 32) }
	start := time.Now()
	if subtle.ConstantTimeCompare(hash(password), want) != 1 {
		t.Fatal("Argon2id vector mismatch")
	}
	t.Logf("single hash: %s", time.Since(start))
	if subtle.ConstantTimeCompare(hash([]byte("incorrect")), want) != 0 {
		t.Fatal("wrong password matched")
	}
	start = time.Now()
	var wg sync.WaitGroup
	results := make([][]byte, 2)
	for i := range results {
		wg.Go(func() { results[i] = hash(password) })
	}
	wg.Wait()
	for _, result := range results {
		if subtle.ConstantTimeCompare(result, want) != 1 {
			t.Fatal("concurrent hash mismatch")
		}
	}
	t.Logf("two concurrent hashes: %s", time.Since(start))
}
