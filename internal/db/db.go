package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

const walReaderMaxConns = 4

type dbHandles struct {
	writer *sql.DB
	reader *sql.DB
}

// DB wraps serialized writer and concurrent read-only WAL *sql.DB handles
// behind an atomic pointer so Reopen can swap both pools in place without a
// data race against concurrent queries.
type DB struct {
	handles            atomic.Pointer[dbHandles]
	dedupHandles       atomic.Pointer[dbHandles]
	reopenGen          atomic.Uint64
	lifecycleMu        sync.Mutex
	dedupMu            sync.RWMutex
	path               string
	dedupPath          string
	withoutDedup       bool
	skipDedupMigration bool
	// credKey is the vault.key used to seal config secrets (credentials.go).
	credKey atomic.Pointer[[]byte]
	// storageHealthMu serialises a periodic health result with a switch to
	// on-demand health checks (#961); see WithStorageHealthLock.
	storageHealthMu sync.Mutex
	// Tests can set this before starting a writer to pause it at commit.
	beforeJobAggregateCommit func()
	// Test seam invoked after each non-final or final online backup step.
	afterBackupStep func(more bool)
}

// writer returns the current serialized writer handle.
func (d *DB) writer() *sql.DB { return d.handles.Load().writer }

// reader returns the current read-only WAL pool handle (or the writer handle
// when running in-memory or without WAL).
func (d *DB) reader() *sql.DB { return d.handles.Load().reader }

// Thin forwarders for the *sql.DB methods the codebase calls. Read queries
// route through the WAL reader pool when available; writes, transactions,
// health pings, and raw backup connections stay serialized on the writer.

func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	return d.writer().Exec(query, args...)
}

func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.writer().ExecContext(ctx, query, args...)
}

func (d *DB) Query(query string, args ...any) (*sql.Rows, error) {
	return d.reader().Query(query, args...)
}

func (d *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.reader().QueryContext(ctx, query, args...)
}

func (d *DB) QueryRow(query string, args ...any) *sql.Row {
	return d.reader().QueryRow(query, args...)
}

func (d *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.reader().QueryRowContext(ctx, query, args...)
}

func (d *DB) Begin() (*sql.Tx, error) { return d.writer().Begin() }

func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return d.writer().BeginTx(ctx, opts)
}

func (d *DB) Ping() error { return d.writer().Ping() }

func (d *DB) PingContext(ctx context.Context) error { return d.writer().PingContext(ctx) }

func (d *DB) Conn(ctx context.Context) (*sql.Conn, error) { return d.writer().Conn(ctx) }

func (d *DB) Close() error {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()

	d.reopenGen.Add(1)
	d.dedupMu.Lock()
	dedupErr := closeHandles(d.dedupHandles.Swap(nil))
	d.dedupMu.Unlock()

	primaryErr := closeHandles(d.handles.Load())
	return errors.Join(primaryErr, dedupErr)
}

func closeHandles(h *dbHandles) error {
	if h == nil {
		return nil
	}
	var readerErr error
	if h.reader != nil && h.reader != h.writer {
		readerErr = h.reader.Close()
	}
	var writerErr error
	if h.writer != nil {
		writerErr = h.writer.Close()
	}
	return errors.Join(readerErr, writerErr)
}

// Path returns the filesystem path of the database.
func (d *DB) Path() string {
	return d.path
}

func (d *DB) reopenGeneration() uint64 {
	if d == nil {
		return 0
	}
	return d.reopenGen.Load()
}

func isMemoryDB(path string) bool {
	if path == "" || path == ":memory:" {
		return true
	}
	lower := strings.ToLower(path)
	if strings.Contains(lower, ":memory:") || strings.Contains(lower, "mode=memory") {
		return true
	}
	if strings.HasPrefix(lower, "file:") {
		if u, err := url.Parse(path); err == nil {
			if strings.EqualFold(u.Query().Get("mode"), "memory") {
				return true
			}
		}
	}
	return false
}

func sqliteFileURI(path, rawQuery string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve database path: %w", err)
	}
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	return (&url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: rawQuery,
	}).String(), nil
}

func writerDSN(path string) (string, error) {
	const writerQuery = "_txlock=immediate" +
		"&_pragma=busy_timeout(30000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=journal_size_limit(67108864)"
	if isMemoryDB(path) || strings.HasPrefix(strings.ToLower(path), "file:") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + writerQuery, nil
	}
	return sqliteFileURI(path, writerQuery)
}

func readerDSN(path string) (string, error) {
	const readerQuery = "mode=ro" +
		"&_pragma=query_only(ON)" +
		"&_pragma=busy_timeout(30000)" +
		"&_pragma=foreign_keys(ON)"
	if isMemoryDB(path) {
		return "", errors.New("reader pool does not support in-memory databases")
	}
	if strings.HasPrefix(strings.ToLower(path), "file:") {
		u, err := url.Parse(path)
		if err != nil {
			return "", fmt.Errorf("parse database file URI: %w", err)
		}
		var kept []string
		if u.RawQuery != "" {
			for _, part := range strings.Split(u.RawQuery, "&") {
				if part == "" {
					continue
				}
				key, _, _ := strings.Cut(part, "=")
				if unescaped, uerr := url.QueryUnescape(key); uerr == nil {
					key = unescaped
				}
				if strings.EqualFold(key, "mode") {
					continue
				}
				kept = append(kept, part)
			}
		}
		kept = append(kept, readerQuery)
		u.RawQuery = strings.Join(kept, "&")
		return u.String(), nil
	}
	return sqliteFileURI(path, readerQuery)
}

func openReaderPool(path string, openFn func(string) (*sql.DB, error)) (*sql.DB, error) {
	dsn, err := readerDSN(path)
	if err != nil {
		return nil, err
	}
	readerDB, err := openFn(dsn)
	if err != nil {
		return nil, err
	}
	readerDB.SetMaxOpenConns(walReaderMaxConns)
	readerDB.SetMaxIdleConns(walReaderMaxConns)
	if err := readerDB.Ping(); err != nil {
		_ = readerDB.Close()
		return nil, err
	}
	return readerDB, nil
}

// Open opens the primary vault.db and its dedup.db.
//
// In hybrid mode (ADR 0002) path is in RAM and only periodic snapshots reach
// persistent storage: a crash loses every write since the last one. State that
// must survive a crash goes to an fsynced file on flash or the pool, outside
// this database; the Drill Target recovery journal
// (engine.DrillTargetJournal) is the pattern to follow.
func Open(path string) (*DB, error) {
	return OpenWithOptions(path, OpenOptions{})
}

// OpenWithoutDedup opens only the primary vault.db without opening or
// migrating dedup.db. Used for snapshot inspection, validation, and sealing.
func OpenWithoutDedup(path string) (*DB, error) {
	return OpenWithOptions(path, OpenOptions{WithoutDedup: true})
}

// OpenWithOptions opens the primary vault.db and initializes dedup.db according
// to opts.
func OpenWithOptions(path string, opts OpenOptions) (*DB, error) {
	dsn, err := writerDSN(path)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	d, err := openWithWriterDSN(path, dsn, func(dsn string) (*sql.DB, error) {
		return sql.Open("sqlite", dsn)
	})
	if err != nil {
		return nil, err
	}
	d.skipDedupMigration = opts.SkipDedupMigration
	if err := d.initDedup(opts); err != nil {
		_ = closeHandles(d.handles.Load())
		return nil, err
	}
	return d, nil
}

func openWithWriterDSN(path, dsn string, openReaderFn func(string) (*sql.DB, error)) (*DB, error) {
	// modernc.org/sqlite only understands the _pragma=name(value) DSN form
	// (plus _txlock/_time_format). The old _journal_mode=/_busy_timeout=
	// params were silently ignored, leaving fresh databases in rollback
	// journal mode with no busy timeout. DSN pragmas apply to every
	// connection database/sql opens, unlike a one-off Exec.
	// journal_size_limit bounds how large the WAL file stays after
	// checkpoints; it can still grow past it during long transactions.
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// SQLite only supports a single writer. Limiting connections to 1
	// prevents "database is locked" errors from concurrent goroutines.
	sqlDB.SetMaxOpenConns(1)

	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	// The journal_mode pragma reports the resulting mode instead of erroring
	// when WAL can't be enabled (e.g. a filesystem without shared-memory
	// support), and the driver discards that result — so check explicitly.
	var mode string
	if err := sqlDB.QueryRow("PRAGMA journal_mode").Scan(&mode); err == nil && mode != "wal" {
		log.Printf("Warning: database %s runs in journal_mode=%s — WAL is unavailable on this filesystem; access under contention will be slower", path, mode)
	}

	if _, err := sqlDB.Exec(schema); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	// Run idempotent ALTER TABLE migrations for new columns.
	for _, m := range alterMigrations {
		_, _ = sqlDB.Exec(m) //nolint:errcheck // duplicate column errors expected
	}

	// Row rewrites that must run after the columns exist. These are not
	// expected to fail, so a failure is reported rather than ignored.
	for _, m := range dataMigrations {
		if res, err := sqlDB.Exec(m); err != nil {
			log.Printf("Warning: data migration failed (%s): %v", m, err)
		} else if n, aerr := res.RowsAffected(); aerr == nil && n > 0 {
			log.Printf("db: data migration updated %d row(s): %s", n, m)
		}
	}

	if err := migrateDiscordBackupMute(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate Discord backup mute: %w", err)
	}
	if err := migrateNotificationChannels(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate notification channels: %w", err)
	}
	for _, m := range failureChannelEventMigrations {
		if err := subscribeFailureChannelsOnce(sqlDB, m.event, m.markerKey); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("migrate %s subscriptions: %w", m.event, err)
		}
	}

	readerDB := sqlDB
	if !isMemoryDB(path) && strings.EqualFold(mode, "wal") {
		if rdb, rerr := openReaderPool(path, openReaderFn); rerr != nil {
			log.Printf("Warning: opening read-only WAL pool for %s (%v) — falling back to single connection", path, rerr)
		} else {
			readerDB = rdb
		}
	}

	h := &dbHandles{writer: sqlDB, reader: readerDB}
	d := &DB{path: path}
	d.handles.Store(h)
	if err := d.insertDefaultSettings(); err != nil {
		_ = closeHandles(h)
		return nil, fmt.Errorf("seed default settings: %w", err)
	}
	return d, nil
}

// Reopen re-opens the database at the same path and atomically swaps the
// underlying writer and reader handles in place. Every component (server,
// scheduler, runner, hub) shares this *DB pointer, so after Reopen they all
// see the new database. Used after RestoreDB swaps the file on disk, so the
// daemon keeps running without a restart.
// Known limitation: concurrent queries during the Close→Reopen window can
// see transient "database is closed" errors — an availability blip during
// deliberate maintenance, not corruption and not a data race (the swap is
// atomic). Fallback if this misbehaves in practice: a restart endpoint.
func (d *DB) Reopen() error {
	d.lifecycleMu.Lock()
	d.dedupMu.RLock()
	opts := OpenOptions{
		DedupPath:          d.dedupPath,
		WithoutDedup:       d.withoutDedup,
		SkipDedupMigration: d.skipDedupMigration,
	}
	d.dedupMu.RUnlock()

	nd, err := OpenWithOptions(d.path, opts)
	if err != nil {
		d.lifecycleMu.Unlock()
		return fmt.Errorf("reopening database: %w", err)
	}
	old := d.handles.Swap(nd.handles.Load())
	d.reopenGen.Add(1)
	if old != nil {
		_ = closeHandles(old)
	}
	d.dedupMu.Lock()
	oldDedup := d.dedupHandles.Swap(nd.dedupHandles.Load())
	d.dedupPath = nd.dedupPath
	d.dedupMu.Unlock()
	if oldDedup != nil {
		_ = closeHandles(oldDedup)
	}
	d.lifecycleMu.Unlock()

	// A restored database can predate sealing. It stays usable either way, so
	// a failure here is retried at the next boot rather than failing the swap.
	if _, err := d.SealSecretsAtRest(); err != nil {
		log.Printf("Warning: sealing secrets in the reopened database: %v", err)
	}
	return nil
}

const (
	vacuumMinReclaimBytes    int64 = 16 << 20 // 16 MiB
	vacuumMinFreelistPercent int64 = 10       // 10%
)

// Vacuum reclaims free space in the database file unconditionally.
func (d *DB) Vacuum() error {
	return d.VacuumContext(context.Background())
}

// VacuumContext reclaims free space in the database file unconditionally.
func (d *DB) VacuumContext(ctx context.Context) error {
	_, err := d.ExecContext(ctx, "VACUUM")
	return err
}

// VacuumIfNeeded runs VACUUM when SQLite reports at least 16 MiB of
// reclaimable freelist space and at least 10% free pages. It returns true
// when VACUUM ran.
func (d *DB) VacuumIfNeeded(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	conn, err := d.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("acquire connection for vacuum check: %w", err)
	}
	defer conn.Close()

	var stats [3]int64
	for i, pragma := range []string{"freelist_count", "page_count", "page_size"} {
		if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&stats[i]); err != nil {
			return false, fmt.Errorf("read %s: %w", pragma, err)
		}
	}

	if !shouldVacuumPages(stats[0], stats[1], stats[2]) {
		return false, nil
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return false, fmt.Errorf("vacuum database: %w", err)
	}
	return true, nil
}

func shouldVacuumPages(freelistCount, pageCount, pageSize int64) bool {
	if pageCount <= 0 || freelistCount <= 0 || pageSize <= 0 {
		return false
	}
	if freelistCount*pageSize < vacuumMinReclaimBytes {
		return false
	}
	return freelistCount*100 >= pageCount*vacuumMinFreelistPercent
}

// IntegrityCheck runs PRAGMA integrity_check and returns nil if the
// result is "ok". Otherwise returns an error containing the first
// failure line. Use this after restoring a snapshot to confirm the
// on-disk file is not corrupt before promoting it to the working DB.
func (d *DB) IntegrityCheck() error {
	rows, err := d.Query(`PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return fmt.Errorf("integrity_check: empty result")
	}
	var first string
	if err := rows.Scan(&first); err != nil {
		return fmt.Errorf("integrity_check scan: %w", err)
	}
	if first != "ok" {
		return fmt.Errorf("integrity_check failed: %s", first)
	}
	return nil
}

// insertDefaultSettings seeds key/value rows for settings introduced by schema
// migrations. INSERT OR IGNORE makes this safe to call on every Open.
func (d *DB) insertDefaultSettings() error {
	defaults := []struct{ key, value string }{
		{"log_level", "info"},
		{"retry_max_default", "2"},
		{"retry_delays_default", "[900,3600,14400]"},
		{"breaker_fail_threshold", "3"},
		{"breaker_close_successes", "2"},
		{"dedup_compaction_min_dead_ratio", "0.5"},
		// Anomaly detection defaults (2026-05-30).
		{"anomaly_detection_enabled", "true"},
		{"anomaly_sensitivity_default", "balanced"},
		{"anomaly_notify_min_severity", "critical"},
		// Storage resilience defaults (2026-06-01).
		{"storage_verbose_logging", "false"},
	}
	for _, kv := range defaults {
		if _, err := d.Exec(
			`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`,
			kv.key, kv.value,
		); err != nil {
			return fmt.Errorf("seeding setting %s: %w", kv.key, err)
		}
	}
	return nil
}
