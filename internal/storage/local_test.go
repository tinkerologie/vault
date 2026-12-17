package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalWrite(t *testing.T) {
	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)

	data := []byte("hello vault")
	err := adapter.Write("test/backup.tar", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	r, err := adapter.Read("test/backup.tar")
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	defer r.Close()

	got, _ := io.ReadAll(r)
	if !bytes.Equal(got, data) {
		t.Errorf("Read() = %q, want %q", got, data)
	}
}

func TestLocalList(t *testing.T) {
	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)

	adapter.Write("backups/a.tar", bytes.NewReader([]byte("a")))
	adapter.Write("backups/b.tar", bytes.NewReader([]byte("b")))
	adapter.Write("other/c.tar", bytes.NewReader([]byte("c")))

	files, err := adapter.List("backups")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(files) != 2 {
		t.Errorf("List() returned %d files, want 2", len(files))
	}
	for _, f := range files {
		if strings.Contains(f.Path, `\`) || !strings.HasPrefix(f.Path, "backups/") {
			t.Errorf("List() returned non-slash storage path %q, want backups/<name>", f.Path)
		}
	}
}

func TestLocalDelete(t *testing.T) {
	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)

	adapter.Write("test.tar", bytes.NewReader([]byte("data")))
	if err := adapter.Delete("test.tar"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	_, err := adapter.Read("test.tar")
	if err == nil {
		t.Error("Read() after Delete() should fail")
	}
}

func TestLocalTestConnection(t *testing.T) {
	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)
	if err := adapter.TestConnection(); err != nil {
		t.Fatalf("TestConnection() error = %v", err)
	}

	bad := NewLocalAdapter(filepath.Join(dir, "nonexistent"))
	if err := bad.TestConnection(); err == nil {
		t.Error("TestConnection() on bad path should fail")
	}
}

func TestLocalStat(t *testing.T) {
	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)

	adapter.Write("test.tar", bytes.NewReader([]byte("hello")))
	info, err := adapter.Stat("test.tar")
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Size != 5 {
		t.Errorf("Size = %d, want 5", info.Size)
	}
}

func TestLocalReadRange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := NewLocalAdapter(dir)

	payload := []byte("the quick brown fox jumps over the lazy dog")
	if err := a.Write("file.bin", bytes.NewReader(payload)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	// Bytes 10..14 inclusive = "brown" (length 5 starting at offset 10).
	rc, err := a.ReadRange("file.bin", 10, 5)
	if err != nil {
		t.Fatalf("ReadRange() error = %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(got) != "brown" {
		t.Fatalf("ReadRange returned %q, want %q", got, "brown")
	}

	// Reading past EOF on the tail: length straddling EOF should return only
	// the bytes that exist (io.LimitReader naturally surfaces io.EOF here).
	rc, err = a.ReadRange("file.bin", int64(len(payload)-3), 100)
	if err != nil {
		t.Fatalf("ReadRange tail error = %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll tail error = %v", err)
	}
	if string(got) != "dog" {
		t.Fatalf("ReadRange tail = %q, want %q", got, "dog")
	}

	// Offset at or beyond EOF must return an error rather than empty bytes.
	if _, err := a.ReadRange("file.bin", int64(len(payload)), 5); err == nil {
		t.Fatal("ReadRange at EOF should error, got nil")
	}
	if _, err := a.ReadRange("file.bin", int64(len(payload))+100, 5); err == nil {
		t.Fatal("ReadRange past EOF should error, got nil")
	}
}

func TestLocalGetCapacity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := NewLocalAdapter(dir)
	cap, err := a.GetCapacity(context.Background())
	if err != nil {
		t.Fatalf("GetCapacity: %v", err)
	}
	if cap.Source != "statfs" {
		t.Errorf("source = %q, want statfs", cap.Source)
	}
	if cap.TotalBytes <= 0 {
		t.Errorf("TotalBytes = %d, want > 0", cap.TotalBytes)
	}
	if cap.UsedBytes < 0 {
		t.Errorf("UsedBytes = %d, want >= 0", cap.UsedBytes)
	}
	if cap.UsedBytes > cap.TotalBytes {
		t.Errorf("UsedBytes %d > TotalBytes %d", cap.UsedBytes, cap.TotalBytes)
	}
	if cap.ProbedAt.IsZero() {
		t.Error("ProbedAt unset")
	}
}

func TestLocalGetCapacityContextCancelled(t *testing.T) {
	t.Parallel()
	a := NewLocalAdapter(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := a.GetCapacity(ctx)
	if err == nil {
		t.Fatal("expected ctx.Err() when context already cancelled")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestLocalRejectsTraversal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	adapter := NewLocalAdapter(dir)
	outside := filepath.Join(dir, "..", "outside.txt")

	if err := adapter.Write("../../outside.txt", bytes.NewReader([]byte("blocked"))); err == nil {
		t.Fatal("Write() should reject traversal path")
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("expected no file outside base path, got err=%v", err)
	}
	if _, err := adapter.Read("../../outside.txt"); err == nil {
		t.Fatal("Read() should reject traversal path")
	}
	if _, err := adapter.List("../../"); err == nil {
		t.Fatal("List() should reject traversal path")
	}
	if _, err := adapter.Stat("../../outside.txt"); err == nil {
		t.Fatal("Stat() should reject traversal path")
	}
	if err := adapter.Delete("../../outside.txt"); err == nil {
		t.Fatal("Delete() should reject traversal path")
	}
}
