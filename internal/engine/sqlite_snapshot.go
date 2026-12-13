package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// SQLite Online Backup (#791).
//
// A SQLite database that is being written while its files are copied can be
// captured torn: the main file from one moment, the -wal from another. Vault
// instead takes a host-side Online Backup through modernc.org/sqlite (pure Go,
// no CGO, no sqlite3 binary in the container), verifies the copy with
// PRAGMA integrity_check, and archives the copy in place of the raw files.

// DatabaseSQLite is the Database Dump kind of a SQLite Online Backup.
const DatabaseSQLite DatabaseKind = "sqlite"

// sqliteHeader is the 16-byte magic every SQLite 3 database file starts with.
var sqliteHeader = []byte("SQLite format 3\x00")

// SQLite check modes, as recorded in SQLiteCheck.Mode.
const (
	SQLiteIntegrityCheck = "integrity_check"
	SQLiteQuickCheck     = "quick_check"
)

var (
	// sqliteQuickCheckThreshold is the size above which the faster
	// PRAGMA quick_check replaces the full integrity_check. A variable so
	// tests can exercise the switch without a gigabyte fixture.
	sqliteQuickCheckThreshold int64 = 1 << 30
	// sqliteCheckTimeout bounds one database's check.
	sqliteCheckTimeout = 5 * time.Minute
	// sqliteBusyBudget bounds how long a snapshot retries a database another
	// process has locked (a rollback-journal writer mid-commit).
	sqliteBusyBudget = 30 * time.Second
	// sqliteBusyBackoff is the first wait between busy retries; it doubles up
	// to one second.
	sqliteBusyBackoff = 50 * time.Millisecond
)

// sqliteMaxIntegrityProblems bounds the problems a check reports: the first
// few name the damage, thousands more would only bloat the run log.
const sqliteMaxIntegrityProblems = 20

// SQLiteCheck is the outcome of CheckSQLiteIntegrity.
type SQLiteCheck struct {
	// Mode is SQLiteIntegrityCheck or SQLiteQuickCheck.
	Mode string `json:"mode"`
	// OK is true when SQLite reported the database intact.
	OK bool `json:"ok"`
	// Problems holds SQLite's findings (at most sqliteMaxIntegrityProblems)
	// when OK is false.
	Problems []string `json:"problems,omitempty"`
	// Bytes is the database file's size.
	Bytes int64 `json:"bytes"`
}

// IsSQLiteDatabaseFile reports whether path is a regular file that starts
// with the 16-byte SQLite 3 header.
func IsSQLiteDatabaseFile(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- callers pass paths inside an authorised backup source or staging directory
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, len(sqliteHeader))
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return bytes.Equal(head, sqliteHeader)
}

// sqliteURI renders path as a SQLite file: URI, escaping the characters a URI
// would otherwise treat as delimiters (?, #, %, spaces).
func sqliteURI(path, query string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", path, err)
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash, RawQuery: query}).String(), nil
}

// CheckSQLiteIntegrity verifies a database file read-only: PRAGMA
// integrity_check up to 1 GiB, PRAGMA quick_check above, under a 5-minute
// timeout. It is meant for private copies — a staged snapshot or a file a
// Restore Drill extracted — and never writes the database.
//
// The error return is for a check that could not run (missing file, timeout,
// cancellation). A file SQLite cannot read as a database is a failed check:
// OK is false and Problems says why.
func CheckSQLiteIntegrity(ctx context.Context, path string) (SQLiteCheck, error) {
	info, err := os.Stat(path)
	if err != nil {
		return SQLiteCheck{}, fmt.Errorf("checking SQLite database: %w", err)
	}
	check := SQLiteCheck{Mode: SQLiteIntegrityCheck, Bytes: info.Size()}
	if info.Size() > sqliteQuickCheckThreshold {
		check.Mode = SQLiteQuickCheck
	}
	ctx, cancel := context.WithTimeout(ctx, sqliteCheckTimeout)
	defer cancel()

	uri, err := sqliteURI(path, "mode=ro")
	if err != nil {
		return check, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return check, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// The pragma name comes from the two constants above and the limit is a
	// constant: nothing here is caller-controlled.
	q := fmt.Sprintf("PRAGMA %s(%d)", check.Mode, sqliteMaxIntegrityProblems)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return failedSQLiteCheck(ctx, check, err)
	}
	defer rows.Close()
	var findings []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return failedSQLiteCheck(ctx, check, err)
		}
		if len(findings) < sqliteMaxIntegrityProblems {
			findings = append(findings, line)
		}
	}
	if err := rows.Err(); err != nil {
		return failedSQLiteCheck(ctx, check, err)
	}
	if len(findings) == 1 && findings[0] == "ok" {
		check.OK = true
		return check, nil
	}
	if len(findings) == 0 {
		findings = []string{check.Mode + " returned no result"}
	}
	check.Problems = findings
	return check, nil
}

// failedSQLiteCheck turns a SQLite error into a failed verdict, unless the
// check was cut short by the timeout or cancellation, which is an error.
func failedSQLiteCheck(ctx context.Context, check SQLiteCheck, err error) (SQLiteCheck, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return check, fmt.Errorf("%s did not finish within %s: %w", check.Mode, sqliteCheckTimeout, ctxErr)
		}
		return check, ctxErr
	}
	check.Problems = []string{err.Error()}
	return check, nil
}

// isSQLiteBusy reports a SQLITE_BUSY or SQLITE_LOCKED result (including their
// extended codes): the database is locked by someone else, try again later.
func isSQLiteBusy(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
		return true
	}
	return false
}

// snapshotSQLite copies the database at src into a new file dst with the
// SQLite Online Backup API, and returns the snapshot's size.
//
// The source is opened read-only (mode=ro), so Vault never checkpoints,
// rewrites or deletes a database or -wal file it backs up. The whole copy is
// one Step(-1): it runs inside a single read transaction, so the snapshot is
// one consistent point in time that includes every committed WAL frame, and a
// concurrent writer is never blocked in WAL mode. A source that another
// process has locked (SQLITE_BUSY/SQLITE_LOCKED) is retried with backoff for
// at most sqliteBusyBudget. dst must not exist; it is removed on failure.
//
// Cancellation is checked before the copy and between retries; a Step in
// progress runs to completion because SQLite cannot interrupt a backup step.
func snapshotSQLite(ctx context.Context, src, dst string) (n int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Reserve the destination without following an existing file or link.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a Vault staging directory
	if err != nil {
		return 0, fmt.Errorf("creating SQLite snapshot file: %w", err)
	}
	_ = f.Close()
	defer func() {
		if err != nil {
			_ = os.Remove(dst)
			_ = os.Remove(dst + "-journal")
		}
	}()

	srcURI, err := sqliteURI(src, "mode=ro")
	if err != nil {
		return 0, err
	}
	dstURI, err := sqliteURI(dst, "mode=rw")
	if err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", srcURI)
	if err != nil {
		return 0, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("opening SQLite database: %w", err)
	}
	defer conn.Close()

	err = conn.Raw(func(driverConn any) (err error) {
		type backuper interface {
			NewBackup(string) (*sqlite.Backup, error)
		}
		b, ok := driverConn.(backuper)
		if !ok {
			return errors.New("the SQLite driver does not support online backup")
		}
		bk, err := b.NewBackup(dstURI)
		if err != nil {
			return fmt.Errorf("starting SQLite online backup: %w", err)
		}
		defer func() {
			if finishErr := bk.Finish(); err == nil && finishErr != nil {
				err = fmt.Errorf("finishing SQLite online backup: %w", finishErr)
			}
		}()
		return stepSQLiteBackup(ctx, bk.Step)
	})
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return 0, fmt.Errorf("reading SQLite snapshot size: %w", err)
	}
	return info.Size(), nil
}

// stepSQLiteBackup runs Step(-1) until the backup is done, retrying a busy
// source within sqliteBusyBudget.
func stepSQLiteBackup(ctx context.Context, step func(int32) (bool, error)) error {
	deadline := time.Now().Add(sqliteBusyBudget)
	wait := sqliteBusyBackoff
	for {
		more, err := step(-1)
		switch {
		case err == nil && !more:
			return nil
		case err == nil:
			// Step(-1) copies every remaining page; "more" only follows a
			// source that changed under a restarted backup. Go again.
			continue
		case !isSQLiteBusy(err):
			return fmt.Errorf("copying SQLite database: %w", err)
		case time.Now().Add(wait).After(deadline):
			return fmt.Errorf("copying SQLite database: still locked by another process after %s: %w", sqliteBusyBudget, err)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if wait *= 2; wait > time.Second {
			wait = time.Second
		}
	}
}
