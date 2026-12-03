package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReaderPoolOverlappingReadsAndQueryOnly(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault #1?.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Verify reader connections enforce query_only=ON.
	var queryOnly int
	if err := d.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil {
		t.Fatalf("reader PRAGMA query_only: %v", err)
	}
	if queryOnly != 1 {
		t.Fatalf("reader query_only = %d, want 1", queryOnly)
	}

	// Verify overlapping Query calls succeed concurrently across pooled reader connections.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	const readers = 4
	heldRows := make([]*sql.Rows, 0, readers)
	defer func() {
		for _, r := range heldRows {
			_ = r.Close()
		}
	}()

	for i := range readers {
		rows, err := d.QueryContext(ctx, "SELECT key, value FROM settings")
		if err != nil {
			t.Fatalf("overlapping QueryContext #%d failed: %v", i, err)
		}
		if !rows.Next() {
			t.Fatalf("overlapping QueryContext #%d returned no rows (err=%v)", i, rows.Err())
		}
		heldRows = append(heldRows, rows)
	}

	// Verify each of the 4 leased reader connections rejects writes.
	rPool := d.reader()
	if rPool == nil || rPool == d.writer() {
		t.Fatalf("expected distinct reader pool for file-backed WAL DB")
	}
	conns := make([]*sql.Conn, 0, readers)
	for _, r := range heldRows {
		_ = r.Close()
	}
	heldRows = nil

	for i := range readers {
		c, err := rPool.Conn(ctx)
		if err != nil {
			t.Fatalf("reader Conn #%d: %v", i, err)
		}
		conns = append(conns, c)
		var qo int
		if err := c.QueryRowContext(ctx, "PRAGMA query_only").Scan(&qo); err != nil || qo != 1 {
			t.Fatalf("reader conn #%d query_only = %d (err=%v), want 1", i, qo, err)
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('ro_test', 'x')`); err == nil {
			t.Fatalf("reader conn #%d permitted write", i)
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}

	// Verify reads still complete immediately while the single writer connection is held open.
	writerConn, err := d.Conn(ctx)
	if err != nil {
		t.Fatalf("writer Conn: %v", err)
	}
	defer writerConn.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			var v string
			if err := d.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'log_level'`).Scan(&v); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("read while writer held failed: %v", err)
	}

	// Verify another writer wait still respects context timeout while writerConn is held.
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer waitCancel()
	if _, err := d.ExecContext(waitCtx, `INSERT OR REPLACE INTO settings (key, value) VALUES ('w', '1')`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer ExecContext while Conn held = %v, want context.DeadlineExceeded", err)
	}
}

func TestMemoryDBSharesSingleHandle(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if d.reader() != d.writer() {
		t.Fatalf("expected :memory: DB to share single writer/reader handle")
	}
	if err := d.SetSetting("mem_key", "mem_val"); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetSetting("mem_key", "")
	if err != nil || got != "mem_val" {
		t.Fatalf("GetSetting on :memory: = %q, %v", got, err)
	}
}

func TestSetAssistantRestoreGrantUsesWriter(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx := t.Context()
	created, err := d.CreateAssistantKey(ctx, "assistant-1", "digest-1")
	if err != nil {
		t.Fatal(err)
	}

	granted, err := d.SetAssistantRestoreGrant(ctx, created.ID, "allow")
	if err != nil {
		t.Fatalf("SetAssistantRestoreGrant(allow): %v", err)
	}
	if granted.RestoreGrant != "allow" {
		t.Fatalf("RestoreGrant = %q, want allow", granted.RestoreGrant)
	}

	revoked, err := d.SetAssistantRestoreGrant(ctx, created.ID, "")
	if err != nil {
		t.Fatalf("SetAssistantRestoreGrant(revoke): %v", err)
	}
	if revoked.RestoreGrant != "" {
		t.Fatalf("RestoreGrant after revoke = %q, want empty", revoked.RestoreGrant)
	}

	if _, err := d.SetAssistantRestoreGrant(ctx, 999999, "allow"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ID error = %v, want ErrNotFound", err)
	}
}

func TestNonWALAndReaderFailureFallback(t *testing.T) {
	t.Run("rollback journal falls back to single handle", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "rollback.db")
		dsn, err := sqliteFileURI(path, "_txlock=immediate&_pragma=busy_timeout(30000)&_pragma=journal_mode(DELETE)&_pragma=foreign_keys(ON)")
		if err != nil {
			t.Fatal(err)
		}
		d, err := openWithWriterDSN(path, dsn, func(dsn string) (*sql.DB, error) {
			t.Fatalf("reader pool should not be opened for non-WAL database")
			return nil, nil
		})
		if err != nil {
			t.Fatalf("openWithWriterDSN: %v", err)
		}
		defer d.Close()

		if d.reader() != d.writer() {
			t.Fatalf("expected non-WAL database to share writer and reader handle")
		}
		var mode string
		if err := d.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if mode != "delete" {
			t.Fatalf("journal_mode = %q, want delete", mode)
		}
		if err := d.SetSetting("rollback_k", "rollback_v"); err != nil {
			t.Fatal(err)
		}
		got, err := d.GetSetting("rollback_k", "")
		if err != nil || got != "rollback_v" {
			t.Fatalf("GetSetting = %q, %v", got, err)
		}
	})

	t.Run("reader pool open failure falls back to writer", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wal-fallback.db")
		dsn, err := writerDSN(path)
		if err != nil {
			t.Fatal(err)
		}
		d, err := openWithWriterDSN(path, dsn, func(string) (*sql.DB, error) {
			return nil, errors.New("simulated reader open error")
		})
		if err != nil {
			t.Fatalf("openWithWriterDSN: %v", err)
		}
		defer d.Close()

		if d.reader() != d.writer() {
			t.Fatalf("expected failed reader open to fall back to writer handle")
		}
		if err := d.SetSetting("fb_k", "fb_v"); err != nil {
			t.Fatal(err)
		}
		got, err := d.GetSetting("fb_k", "")
		if err != nil || got != "fb_v" {
			t.Fatalf("GetSetting = %q, %v", got, err)
		}
	})

	t.Run("reader pool ping failure falls back to writer", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wal-ping-fallback.db")
		dsn, err := writerDSN(path)
		if err != nil {
			t.Fatal(err)
		}
		missingRoDSN, err := sqliteFileURI(filepath.Join(t.TempDir(), "does-not-exist.db"), "mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		d, err := openWithWriterDSN(path, dsn, func(string) (*sql.DB, error) {
			return sql.Open("sqlite", missingRoDSN)
		})
		if err != nil {
			t.Fatalf("openWithWriterDSN: %v", err)
		}
		defer d.Close()

		if d.reader() != d.writer() {
			t.Fatalf("expected failed reader ping to fall back to writer handle")
		}
	})

	t.Run("query-parameterized memory URI shares single handle", func(t *testing.T) {
		d, err := Open("file:memdb_test?mode=memory&cache=shared")
		if err != nil {
			t.Fatalf("Open memory URI: %v", err)
		}
		defer d.Close()
		if d.reader() != d.writer() {
			t.Fatalf("expected memory URI to share single handle")
		}
	})

	t.Run("repeated Close and Reopen leave shared DB usable", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reopen.db")
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetSetting("k", "v1"); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("second Close() error = %v", err)
		}
		if err := d.Reopen(); err != nil {
			t.Fatalf("Reopen after Close: %v", err)
		}
		defer d.Close()
		got, err := d.GetSetting("k", "")
		if err != nil || got != "v1" {
			t.Fatalf("GetSetting after Reopen = %q, %v", got, err)
		}
		if d.reader() == d.writer() {
			t.Fatalf("expected reopened WAL DB to have distinct reader pool")
		}
	})

	t.Run("zero-value DB Close is a no-op", func(t *testing.T) {
		var zero DB
		if err := zero.Close(); err != nil {
			t.Fatalf("zero Close() = %v", err)
		}
	})
}

func TestDiskFileURIReaderPool(t *testing.T) {
	t.Parallel()
	dbFile := filepath.Join(t.TempDir(), "disk_uri.db")
	uri := "file:" + filepath.ToSlash(dbFile) + "?cache=shared"

	d, err := Open(uri)
	if err != nil {
		t.Fatalf("Open(%q): %v", uri, err)
	}
	defer d.Close()

	if d.reader() == d.writer() {
		t.Fatalf("expected disk file: URI WAL DB to open a distinct read-only reader pool")
	}

	var qo int
	if err := d.QueryRow("PRAGMA query_only").Scan(&qo); err != nil || qo != 1 {
		t.Fatalf("reader PRAGMA query_only = %d (err=%v), want 1", qo, err)
	}
	if _, err := d.reader().Exec(`INSERT INTO settings (key, value) VALUES ('ro_uri', 'x')`); err == nil {
		t.Fatal("reader pool permitted write on disk file: URI")
	}
	if err := d.SetSetting("uri_k", "uri_v"); err != nil {
		t.Fatalf("SetSetting on disk file: URI: %v", err)
	}
	if got, err := d.GetSetting("uri_k", ""); err != nil || got != "uri_v" {
		t.Fatalf("GetSetting = %q (%v), want uri_v", got, err)
	}

	// Also verify a percent-encoded disk file: URI with special characters (#, ?, space).
	encodedURI, err := sqliteFileURI(filepath.Join(t.TempDir(), "disk uri #1?.db"), "cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	dEnc, err := Open(encodedURI)
	if err != nil {
		t.Fatalf("Open(%q): %v", encodedURI, err)
	}
	defer dEnc.Close()
	if dEnc.reader() == dEnc.writer() {
		t.Fatalf("expected encoded disk file: URI WAL DB to open a distinct read-only reader pool")
	}

	// Verify readerDSN overrides mode=rw, preserves non-mode params, and rejects memory DBs.
	gotDSN, err := readerDSN("file:/tmp/example.db?cache=shared&mode=rw")
	if err != nil {
		t.Fatalf("readerDSN: %v", err)
	}
	if !strings.Contains(gotDSN, "cache=shared") || !strings.Contains(gotDSN, "mode=ro") || strings.Contains(gotDSN, "mode=rw") {
		t.Errorf("readerDSN = %q, want cache=shared and mode=ro without mode=rw", gotDSN)
	}
	for _, mem := range []string{":memory:", "file:memdb?mode=memory&cache=shared", "file:memdb?MODE=MEMORY"} {
		if _, err := readerDSN(mem); err == nil {
			t.Errorf("readerDSN(%q) = nil, want rejection for memory DB", mem)
		}
	}
}
