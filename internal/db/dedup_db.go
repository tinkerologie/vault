package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/safepath"
)

// ErrDedupDBNotConfigured is returned when a dedup cache operation runs on a
// DB opened without a dedup database handle (e.g. cache-free validation opens).
var ErrDedupDBNotConfigured = errors.New("dedup database is not configured")

// OpenOptions configures how OpenWithOptions initializes the primary vault.db
// and the dedicated dedup.db chunk index cache.
type OpenOptions struct {
	// DedupPath sets the explicit filesystem path (or ":memory:") for dedup.db.
	// When empty and WithoutDedup is false, ":memory:" primary DBs get an
	// isolated in-memory dedup DB and non-/boot file-backed DBs use a sibling
	// dedup.db in the same directory.
	DedupPath string
	// WithoutDedup opens only the primary vault.db without opening or
	// migrating dedup.db (used for validation, snapshot inspection, and sealing).
	WithoutDedup bool
	// SkipDedupMigration disables migrating legacy dedup_packs/dedup_chunks out
	// of vault.db (used by read-only tools such as `vault mount` that pair a
	// scratch dedup.db with an existing vault.db without mutating vault.db).
	SkipDedupMigration bool
}

const dedupSchema = `
CREATE TABLE IF NOT EXISTS dedup_packs (
	id             TEXT PRIMARY KEY,
	storage_id     INTEGER NOT NULL,
	path           TEXT NOT NULL,
	size_bytes     INTEGER NOT NULL,
	chunk_count    INTEGER NOT NULL,
	created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	pending_delete INTEGER DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_dedup_packs_storage ON dedup_packs(storage_id);

CREATE TABLE IF NOT EXISTS dedup_chunks (
	chunk_id     BLOB NOT NULL,
	storage_id   INTEGER NOT NULL,
	pack_id      TEXT NOT NULL,
	offset       INTEGER NOT NULL,
	length       INTEGER NOT NULL,
	PRIMARY KEY (storage_id, chunk_id),
	FOREIGN KEY (pack_id) REFERENCES dedup_packs(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_dedup_chunks_pack ON dedup_chunks(storage_id, pack_id);
`

var dedupAlterMigrations = []string{
	"ALTER TABLE dedup_packs ADD COLUMN pending_delete INTEGER DEFAULT 0",
}

// IsBootPath reports whether p (as written or via symlink resolution) points
// to /boot or resides beneath /boot.
func IsBootPath(p string) bool {
	if p == "" {
		return false
	}
	cleaned := filepath.Clean(strings.TrimSpace(p))
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if matchesBootPrefix(cleaned) {
		return true
	}
	if resolved, err := safepath.ResolveExistingPrefix(cleaned); err == nil {
		if matchesBootPrefix(resolved) {
			return true
		}
	}
	return false
}

func matchesBootPrefix(p string) bool {
	slash := filepath.ToSlash(p)
	for _, root := range []string{"/boot", "/private/boot"} {
		if slash == root || strings.HasPrefix(slash, root+"/") {
			return true
		}
	}
	return false
}

// ResolveDedupDBPath returns the active dedup.db path for the given snapshot
// path and local working directory. When snapshotPath is non-empty and its
// directory is not under /boot, dedup.db lives alongside it; otherwise it falls
// back to <workingDir>/dedup.db so dedup.db never lands on /boot.
func ResolveDedupDBPath(snapshotPath, workingDir string) (string, error) {
	if snapshotPath != "" {
		snapDir := filepath.Dir(filepath.Clean(snapshotPath))
		if !IsBootPath(snapDir) {
			candidate := filepath.Join(snapDir, "dedup.db")
			if err := ValidateDedupDBPath(candidate, snapshotPath); err == nil {
				return candidate, nil
			}
		}
	}
	if strings.TrimSpace(workingDir) == "" {
		return "", errors.New("working directory is required for dedup.db fallback")
	}
	candidate := filepath.Join(filepath.Clean(workingDir), "dedup.db")
	if err := ValidateDedupDBPath(candidate, ""); err != nil {
		return "", err
	}
	return candidate, nil
}

// ValidateDedupDBPath validates a file-backed dedup.db path. It rejects control
// characters, path traversal, symlinks, paths under /boot (written or resolved),
// and collisions with primaryPath or its SQLite sidecars/artifacts.
func ValidateDedupDBPath(dedupPath, primaryPath string) error {
	_, err := normalizeAndValidateDedupDBPath(dedupPath, primaryPath)
	return err
}

func normalizeAndValidateDedupDBPath(dedupPath, primaryPath string) (string, error) {
	if err := safepath.RejectControlChars(dedupPath); err != nil {
		return "", fmt.Errorf("dedup db path: %w", err)
	}
	trimmed := strings.TrimSpace(dedupPath)
	if trimmed == "" {
		return "", errors.New("dedup db path must not be empty")
	}
	if slices.Contains(strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return "", fmt.Errorf("dedup db path %q must not contain traversal components", dedupPath)
	}
	cleaned, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve dedup db path: %w", err)
	}
	if matchesBootPrefix(cleaned) {
		return "", fmt.Errorf("dedup db path %q must not be located on /boot", cleaned)
	}
	resolved, err := safepath.ResolveExistingPrefix(cleaned)
	if err != nil {
		return "", fmt.Errorf("resolve dedup db path %q: %w", cleaned, err)
	}
	if matchesBootPrefix(resolved) {
		return "", fmt.Errorf("dedup db path %q resolves under /boot (%s)", cleaned, resolved)
	}

	if primaryPath != "" && !isMemoryDB(primaryPath) {
		if err := checkPrimaryCollision(cleaned, resolved, primaryPath); err != nil {
			return "", err
		}
	}

	// Refuse symlinked files or non-regular files at the target or its sidecars.
	for _, p := range []string{cleaned, cleaned + "-wal", cleaned + "-shm", cleaned + "-journal"} {
		info, lerr := safepath.LstatPinned(p)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return "", fmt.Errorf("inspect dedup db path %q: %w", p, lerr)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("dedup db path %q must be a regular file, not a symlink or directory", p)
		}
	}
	return cleaned, nil
}

func checkPrimaryCollision(dedupCleaned, dedupResolved, primaryPath string) error {
	primCleaned, err := filepath.Abs(filepath.Clean(primaryPath))
	if err != nil {
		return fmt.Errorf("resolve primary db path: %w", err)
	}
	primResolved, err := safepath.ResolveExistingPrefix(primCleaned)
	if err != nil {
		primResolved = primCleaned
	}
	for _, candidate := range []struct{ d, p string }{
		{dedupCleaned, primCleaned},
		{dedupResolved, primResolved},
	} {
		if candidate.d == candidate.p {
			return fmt.Errorf("dedup db path %q collides with primary database %q", dedupCleaned, primCleaned)
		}
		if filepath.Dir(candidate.d) == filepath.Dir(candidate.p) {
			dBase := filepath.Base(candidate.d)
			pBase := filepath.Base(candidate.p)
			if dBase == pBase || strings.HasPrefix(dBase, pBase+"-") || strings.HasPrefix(dBase, pBase+".") {
				return fmt.Errorf("dedup db basename %q collides with primary database %q", dBase, pBase)
			}
		}
	}
	return nil
}

func openDedupHandles(dedupPath string) (*dbHandles, error) {
	if !isMemoryDB(dedupPath) {
		dir := filepath.Dir(dedupPath)
		if err := mkdirAllValidated(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create dedup db directory: %w", err)
		}
	}
	dsn, err := writerDSN(dedupPath)
	if err != nil {
		return nil, fmt.Errorf("open dedup database: %w", err)
	}
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open dedup database: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)

	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping dedup database: %w", err)
	}

	var mode string
	if err := sqlDB.QueryRow("PRAGMA journal_mode").Scan(&mode); err == nil && mode != "wal" && !isMemoryDB(dedupPath) {
		log.Printf("Warning: dedup database %s runs in journal_mode=%s — WAL is unavailable on this filesystem; access under contention will be slower", dedupPath, mode)
	}

	if _, err := sqlDB.Exec(dedupSchema); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("run dedup migrations: %w", err)
	}
	for _, m := range dedupAlterMigrations {
		_, _ = sqlDB.Exec(m) //nolint:errcheck // duplicate column errors expected
	}

	readerDB := sqlDB
	if !isMemoryDB(dedupPath) && strings.EqualFold(mode, "wal") {
		if rdb, rerr := openReaderPool(dedupPath, func(d string) (*sql.DB, error) { return sql.Open("sqlite", d) }); rerr != nil {
			log.Printf("Warning: opening read-only WAL pool for dedup db %s (%v) — falling back to single connection", dedupPath, rerr)
		} else {
			readerDB = rdb
		}
	}
	return &dbHandles{writer: sqlDB, reader: readerDB}, nil
}

func (d *DB) resolveInitialDedupPath(opts OpenOptions) (string, bool, error) {
	if opts.WithoutDedup {
		return "", false, nil
	}
	if opts.DedupPath != "" {
		if isMemoryDB(opts.DedupPath) {
			return opts.DedupPath, true, nil
		}
		cleaned, err := normalizeAndValidateDedupDBPath(opts.DedupPath, d.path)
		if err != nil {
			return "", false, err
		}
		return cleaned, true, nil
	}
	if isMemoryDB(d.path) {
		return ":memory:", true, nil
	}
	if IsBootPath(d.path) {
		return "", false, fmt.Errorf("explicit dedup db path required when primary database %q is on /boot", d.path)
	}
	sibling := filepath.Join(filepath.Dir(d.path), "dedup.db")
	cleaned, err := normalizeAndValidateDedupDBPath(sibling, d.path)
	if err != nil {
		return "", false, err
	}
	return cleaned, true, nil
}

func (d *DB) initDedup(opts OpenOptions) error {
	dedupPath, enabled, err := d.resolveInitialDedupPath(opts)
	if err != nil {
		return err
	}
	d.withoutDedup = !enabled
	if !enabled {
		return nil
	}
	h, err := openDedupHandles(dedupPath)
	if err != nil {
		return err
	}
	d.dedupMu.Lock()
	d.dedupPath = dedupPath
	d.dedupHandles.Store(h)
	d.dedupMu.Unlock()

	if !opts.SkipDedupMigration {
		if err := d.migrateLegacyDedup(context.Background()); err != nil {
			_ = closeHandles(h)
			d.dedupHandles.Store(nil)
			return err
		}
	}
	return nil
}

// DedupPath returns the configured dedup.db path (empty when WithoutDedup).
func (d *DB) DedupPath() string {
	d.dedupMu.RLock()
	defer d.dedupMu.RUnlock()
	return d.dedupPath
}

func (d *DB) dedupWriterLocked() (*sql.DB, error) {
	h := d.dedupHandles.Load()
	if h == nil || h.writer == nil {
		return nil, ErrDedupDBNotConfigured
	}
	return h.writer, nil
}

func (d *DB) dedupReaderLocked() (*sql.DB, error) {
	h := d.dedupHandles.Load()
	if h == nil || h.reader == nil {
		return nil, ErrDedupDBNotConfigured
	}
	return h.reader, nil
}

func (d *DB) withDedupWriter(fn func(*sql.DB) error) error {
	d.dedupMu.RLock()
	defer d.dedupMu.RUnlock()
	w, err := d.dedupWriterLocked()
	if err != nil {
		return err
	}
	return fn(w)
}

func (d *DB) withDedupReader(fn func(*sql.DB) error) error {
	d.dedupMu.RLock()
	defer d.dedupMu.RUnlock()
	r, err := d.dedupReaderLocked()
	if err != nil {
		return err
	}
	return fn(r)
}

// WithDedupTx executes fn inside a single serialized transaction on dedup.db.
func (d *DB) WithDedupTx(ctx context.Context, fn func(*sql.Tx) error) error {
	d.dedupMu.RLock()
	defer d.dedupMu.RUnlock()
	w, err := d.dedupWriterLocked()
	if err != nil {
		return err
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ExecDedup executes a write statement against dedup.db.
func (d *DB) ExecDedup(query string, args ...any) (sql.Result, error) {
	d.dedupMu.RLock()
	defer d.dedupMu.RUnlock()
	w, err := d.dedupWriterLocked()
	if err != nil {
		return nil, err
	}
	return w.Exec(query, args...)
}

// QueryRowDedup executes a single-row read query against dedup.db and scans
// the result into dest while holding the dedup reader lock.
func (d *DB) QueryRowDedup(ctx context.Context, query string, args []any, dest ...any) error {
	return d.withDedupReader(func(r *sql.DB) error {
		return r.QueryRowContext(ctx, query, args...).Scan(dest...)
	})
}

// HasDedupPacks reports whether dedup.db currently has at least one pack
// recorded for storageID.
func (d *DB) HasDedupPacks(ctx context.Context, storageID int64) (bool, error) {
	var exists bool
	err := d.withDedupReader(func(r *sql.DB) error {
		return r.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dedup_packs WHERE storage_id = ?)`, storageID).Scan(&exists)
	})
	if err != nil {
		return false, err
	}
	return exists, nil
}

func (d *DB) deleteDedupIndexForStorage(storageDestID int64) error {
	if d.dedupHandles.Load() == nil {
		return nil
	}
	return d.WithDedupTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM dedup_chunks WHERE storage_id = ?", storageDestID); err != nil {
			return fmt.Errorf("delete dedup chunks: %w", err)
		}
		if _, err := tx.Exec("DELETE FROM dedup_packs WHERE storage_id = ?", storageDestID); err != nil {
			return fmt.Errorf("delete dedup packs: %w", err)
		}
		return nil
	})
}

const (
	settingDedupVacuumPending = "dedup_vacuum_pending"
	// SettingLastDedupDBPath records the most recent file-backed dedup.db path
	// used with this vault.db so hybrid startup can detect and retire a stale
	// pool dedup.db after a USB-direct session.
	SettingLastDedupDBPath = "last_dedup_db_path"
)

func tableExistsInSQLDB(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func columnExistsInSQLDB(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func countTableRows(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n) // #nosec G202 -- both callers pass a constant table name
	return n, err
}

func (d *DB) migrateLegacyDedup(ctx context.Context) error {
	primaryWriter := d.writer()

	hasPacks, err := tableExistsInSQLDB(ctx, primaryWriter, "dedup_packs")
	if err != nil {
		return fmt.Errorf("check legacy dedup_packs: %w", err)
	}
	hasChunks, err := tableExistsInSQLDB(ctx, primaryWriter, "dedup_chunks")
	if err != nil {
		return fmt.Errorf("check legacy dedup_chunks: %w", err)
	}

	if hasPacks || hasChunks {
		var packsCount, chunksCount int64
		if hasPacks {
			if packsCount, err = countTableRows(ctx, primaryWriter, "dedup_packs"); err != nil {
				return fmt.Errorf("count legacy dedup_packs: %w", err)
			}
		}
		if hasChunks {
			if chunksCount, err = countTableRows(ctx, primaryWriter, "dedup_chunks"); err != nil {
				return fmt.Errorf("count legacy dedup_chunks: %w", err)
			}
		}

		movedRows := packsCount > 0 || chunksCount > 0
		if movedRows {
			hasPendingCol := false
			if hasPacks {
				if hasPendingCol, err = columnExistsInSQLDB(ctx, primaryWriter, "dedup_packs", "pending_delete"); err != nil {
					return fmt.Errorf("inspect legacy dedup_packs columns: %w", err)
				}
			}
			if err := d.copyLegacyDedupRows(ctx, hasPacks, hasChunks, hasPendingCol); err != nil {
				return err
			}
		}

		if err := d.cleanupLegacyDedupTables(ctx, hasPacks, hasChunks, movedRows); err != nil {
			return err
		}
	}

	return d.completePendingDedupVacuum(ctx)
}

func (d *DB) copyLegacyDedupRows(ctx context.Context, hasPacks, hasChunks, hasPendingCol bool) error {
	absPrimary, err := filepath.Abs(d.path)
	if err != nil {
		return fmt.Errorf("resolve legacy vault.db path: %w", err)
	}
	if _, err := d.writer().ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`); err != nil {
		log.Printf("Warning: checkpoint before legacy dedup migration failed: %v", err)
	}

	return d.withDedupWriter(func(dedupW *sql.DB) error {
		conn, err := dedupW.Conn(ctx)
		if err != nil {
			return fmt.Errorf("acquire dedup connection for migration: %w", err)
		}
		defer conn.Close()

		if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS legacy`, absPrimary); err != nil {
			return fmt.Errorf("attach legacy vault.db: %w", err)
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), `DETACH DATABASE legacy`)
		}()

		if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
			return fmt.Errorf("begin legacy dedup migration: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
			}
		}()

		if hasPacks {
			pendingExpr := "0"
			if hasPendingCol {
				pendingExpr = "COALESCE(s.pending_delete, 0)"
			}
			var conflicts int64
			conflictQuery := `
				SELECT COUNT(*)
				  FROM main.dedup_packs d
				  JOIN legacy.dedup_packs s ON d.id = s.id
				 WHERE d.storage_id <> s.storage_id
				    OR d.path <> s.path
				    OR d.size_bytes <> s.size_bytes
				    OR d.chunk_count <> s.chunk_count
				    OR COALESCE(d.pending_delete, 0) <> ` + pendingExpr
			if err := conn.QueryRowContext(ctx, conflictQuery).Scan(&conflicts); err != nil {
				return fmt.Errorf("check legacy dedup_packs conflicts: %w", err)
			}
			if conflicts > 0 {
				return fmt.Errorf("dedup migration conflict: %d existing pack(s) in dedup.db differ from legacy vault.db", conflicts)
			}

			insertPacks := `
				INSERT OR IGNORE INTO main.dedup_packs
					(id, storage_id, path, size_bytes, chunk_count, created_at, pending_delete)
				SELECT s.id, s.storage_id, s.path, s.size_bytes, s.chunk_count, s.created_at, ` + pendingExpr + `
				  FROM legacy.dedup_packs s`
			if _, err := conn.ExecContext(ctx, insertPacks); err != nil {
				return fmt.Errorf("copy legacy dedup_packs: %w", err)
			}
		}

		if hasChunks {
			var conflicts int64
			if err := conn.QueryRowContext(ctx, `
				SELECT COUNT(*)
				  FROM main.dedup_chunks d
				  JOIN legacy.dedup_chunks s ON d.storage_id = s.storage_id AND d.chunk_id = s.chunk_id
				 WHERE d.pack_id <> s.pack_id
				    OR d.offset <> s.offset
				    OR d.length <> s.length`).Scan(&conflicts); err != nil {
				return fmt.Errorf("check legacy dedup_chunks conflicts: %w", err)
			}
			if conflicts > 0 {
				return fmt.Errorf("dedup migration conflict: %d existing chunk(s) in dedup.db differ from legacy vault.db", conflicts)
			}

			if _, err := conn.ExecContext(ctx, `
				INSERT OR IGNORE INTO main.dedup_chunks
					(chunk_id, storage_id, pack_id, offset, length)
				SELECT chunk_id, storage_id, pack_id, offset, length
				  FROM legacy.dedup_chunks`); err != nil {
				return fmt.Errorf("copy legacy dedup_chunks: %w", err)
			}
		}

		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return fmt.Errorf("commit legacy dedup migration: %w", err)
		}
		committed = true
		return nil
	})
}

func (d *DB) cleanupLegacyDedupTables(ctx context.Context, hasPacks, hasChunks, movedRows bool) error {
	tx, err := d.writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin legacy dedup cleanup: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if movedRows {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO settings (key, value) VALUES (?, '1')`,
			settingDedupVacuumPending); err != nil {
			return fmt.Errorf("record dedup vacuum marker: %w", err)
		}
	}
	for _, tbl := range []struct {
		present bool
		name    string
	}{
		{hasChunks, "dedup_chunks"},
		{hasPacks, "dedup_packs"},
	} {
		if !tbl.present {
			continue
		}
		for _, stmt := range []string{"DELETE FROM ", "DROP TABLE IF EXISTS "} {
			if _, err := tx.ExecContext(ctx, stmt+tbl.name); err != nil {
				return fmt.Errorf("cleanup legacy %s: %w", tbl.name, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy dedup cleanup: %w", err)
	}
	return nil
}

func (d *DB) completePendingDedupVacuum(ctx context.Context) error {
	var pending string
	err := d.writer().QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = ?`, settingDedupVacuumPending).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check dedup vacuum marker: %w", err)
	}
	if pending != "1" {
		return nil
	}
	if err := d.VacuumContext(ctx); err != nil {
		return fmt.Errorf("vacuum vault.db after dedup migration: %w", err)
	}
	if _, err := d.writer().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		log.Printf("Warning: wal_checkpoint(TRUNCATE) after dedup migration VACUUM failed: %v", err)
	}
	if _, err := d.writer().ExecContext(ctx,
		`DELETE FROM settings WHERE key = ?`, settingDedupVacuumPending); err != nil {
		return fmt.Errorf("clear dedup vacuum marker: %w", err)
	}
	log.Println("db: migrated legacy dedup index to dedup.db and compacted vault.db")
	return nil
}

// SameDedupDBLocation reports whether oldPath and newPath refer to the same
// dedup.db file location (accounting for symlinks and same-inode identity).
func SameDedupDBLocation(oldPath, newPath string) bool {
	return sameDedupDBLocation(oldPath, newPath)
}

func sameDedupDBLocation(oldPath, newPath string) bool {
	if oldPath == newPath {
		return true
	}
	oldResolved, err1 := safepath.ResolveExistingPrefix(oldPath)
	newResolved, err2 := safepath.ResolveExistingPrefix(newPath)
	if err1 == nil && err2 == nil && oldResolved == newResolved {
		return true
	}
	if oldInfo, oerr := statValidated(oldPath); oerr == nil {
		if newInfo, nerr := statValidated(newPath); nerr == nil && os.SameFile(oldInfo, newInfo) {
			return true
		}
	}
	if filepath.Base(oldPath) == filepath.Base(newPath) {
		if oldDir, oerr := statValidated(filepath.Dir(oldPath)); oerr == nil {
			if newDir, nerr := statValidated(filepath.Dir(newPath)); nerr == nil && os.SameFile(oldDir, newDir) {
				return true
			}
		}
	}
	return false
}

// stagedDedupMove holds a prepared dedup.db copy at newPath with newH open
// and verified while keeping oldH active until commit() or abort() runs.
type stagedDedupMove struct {
	db      *DB
	oldPath string
	newPath string
	oldH    *dbHandles
	newH    *dbHandles
	locked  bool
}

func (m *stagedDedupMove) commit() (string, string) {
	if m == nil {
		return "", ""
	}
	oldPath, newPath := m.oldPath, m.newPath
	m.db.dedupHandles.Store(m.newH)
	m.db.dedupPath = newPath
	_ = closeHandles(m.oldH)
	if m.locked {
		m.db.dedupMu.Unlock()
		m.locked = false
	}
	return oldPath, newPath
}

func (m *stagedDedupMove) abort() {
	if m == nil {
		return
	}
	_ = closeHandles(m.newH)
	for _, p := range []string{m.newPath, m.newPath + "-wal", m.newPath + "-shm", m.newPath + "-journal", m.newPath + ".tmp"} {
		_ = removeValidated(p)
	}
	if m.locked {
		m.db.dedupMu.Unlock()
		m.locked = false
	}
}

// MoveDedupDB atomically copies the live dedup.db to newPath (including
// committed WAL frames), verifies the target, swaps the shared handle in place,
// closes the old handle, and retires old Vault-owned dedup.db files.
func (d *DB) MoveDedupDB(ctx context.Context, newPath string) (*SnapshotMigration, error) {
	staged, err := d.prepareDedupDBMove(ctx, newPath)
	if err != nil || staged == nil {
		return nil, err
	}
	oldPath, absNew := staged.commit()
	return retireDedupFiles(oldPath, absNew), nil
}

// prepareDedupDBMove stages a verified copy of dedup.db at newPath while
// holding d.dedupMu and keeping the old handle and file intact until the
// caller invokes commit() or abort() on the returned staged move.
func (d *DB) prepareDedupDBMove(ctx context.Context, newPath string) (*stagedDedupMove, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if isMemoryDB(newPath) {
		return nil, errors.New("cannot move dedup.db to an in-memory database")
	}
	absNew, err := normalizeAndValidateDedupDBPath(newPath, d.path)
	if err != nil {
		return nil, fmt.Errorf("validate target dedup db path: %w", err)
	}

	d.dedupMu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			d.dedupMu.Unlock()
			unlocked = true
		}
	}

	oldPath := d.dedupPath
	oldH := d.dedupHandles.Load()
	if oldH == nil || oldPath == "" || isMemoryDB(oldPath) || sameDedupDBLocation(oldPath, absNew) {
		unlock()
		return nil, nil
	}

	if err := mkdirAllValidated(filepath.Dir(absNew), 0o750); err != nil {
		unlock()
		return nil, fmt.Errorf("create target dedup db directory: %w", err)
	}

	if _, ckErr := oldH.writer.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); ckErr != nil {
		log.Printf("dedup move: wal_checkpoint(TRUNCATE) failed: %v (continuing)", ckErr)
	}

	tmp := absNew + ".tmp"
	_ = removeValidated(tmp)
	f, err := openFileValidated(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		unlock()
		return nil, fmt.Errorf("reserve target dedup backup file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = removeValidated(tmp)
		unlock()
		return nil, fmt.Errorf("close target dedup backup file: %w", err)
	}
	uri, err := sqliteFileURI(tmp, "mode=rw")
	if err != nil {
		_ = removeValidated(tmp)
		unlock()
		return nil, fmt.Errorf("build target dedup backup URI: %w", err)
	}
	if err := onlineBackupSQLDB(ctx, oldH.writer, uri, backupPagesPerStep, nil); err != nil {
		_ = removeValidated(tmp)
		unlock()
		return nil, fmt.Errorf("backup dedup.db to %s: %w", absNew, err)
	}

	// Remove any stale sidecars at target before activating the clean backup.
	for _, sidecar := range []string{absNew + "-wal", absNew + "-shm", absNew + "-journal"} {
		_ = removeValidated(sidecar)
	}
	if err := renameValidated(tmp, absNew); err != nil {
		_ = removeValidated(tmp)
		unlock()
		return nil, fmt.Errorf("activate target dedup.db: %w", err)
	}

	newH, err := openDedupHandles(absNew)
	if err != nil {
		_ = removeValidated(absNew)
		unlock()
		return nil, fmt.Errorf("open target dedup.db: %w", err)
	}
	if err := integrityCheckSQLDB(ctx, newH.reader); err != nil {
		_ = closeHandles(newH)
		_ = removeValidated(absNew)
		unlock()
		return nil, fmt.Errorf("verify target dedup.db: %w", err)
	}

	return &stagedDedupMove{
		db:      d,
		oldPath: oldPath,
		newPath: absNew,
		oldH:    oldH,
		newH:    newH,
		locked:  true,
	}, nil
}

func retireDedupFiles(oldPath, newPath string) *SnapshotMigration {
	mig := &SnapshotMigration{From: oldPath, To: newPath, Completed: true}
	failed := 0
	for _, p := range []string{oldPath, oldPath + "-wal", oldPath + "-shm", oldPath + "-journal", oldPath + ".tmp"} {
		switch err := removeValidated(p); {
		case err == nil:
			mig.FilesRetired++
		case !os.IsNotExist(err):
			log.Printf("dedup migration: removing %s: %v", p, err)
			failed++
		}
	}
	if failed > 0 {
		mig.Completed = false
		mig.Warning = fmt.Sprintf("%d dedup file(s) could not be removed from %s", failed, filepath.Dir(oldPath))
	}
	return mig
}

func integrityCheckSQLDB(ctx context.Context, r *sql.DB) error {
	var res string
	if err := r.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("integrity_check failed: %s", res)
	}
	return nil
}
