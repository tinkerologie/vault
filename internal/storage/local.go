package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/fsstat"

	"github.com/tinkerologie/vault/internal/safepath"
)

// createWriteProbe and removeWriteProbe are the filesystem calls behind
// TestConnection's write probe. They are variables only so tests can inject
// write, close and removal failures that a real directory cannot produce.
var (
	createWriteProbe = os.CreateTemp
	removeWriteProbe = os.Remove
)

// LocalAdapter stores backups in a directory on a locally mounted filesystem.
type LocalAdapter struct {
	basePath string
	// rootErr is set when basePath failed ValidateLocalStorageRoot. Every
	// operation returns it before touching the filesystem, so a destination
	// saved before validation existed (or built by a caller that bypasses
	// the factory) fails closed instead of operating on "/" or on the
	// daemon's working directory (issue #514).
	rootErr error
}

// NewLocalAdapter returns an adapter rooted at basePath. An unsafe root (see
// safepath.ValidateLocalStorageRoot) does not panic or return nil: the
// adapter is returned in a failed state and every operation reports the
// validation error. Use NewValidatedLocalAdapter to get the error up front.
func NewLocalAdapter(basePath string) *LocalAdapter {
	cleaned, err := safepath.ValidateLocalStorageRoot(basePath)
	if err != nil {
		return &LocalAdapter{basePath: basePath, rootErr: err}
	}
	return &LocalAdapter{basePath: cleaned}
}

// NewValidatedLocalAdapter is NewLocalAdapter that returns the root
// validation error instead of a failed adapter.
func NewValidatedLocalAdapter(basePath string) (*LocalAdapter, error) {
	a := NewLocalAdapter(basePath)
	if a.rootErr != nil {
		return nil, a.rootErr
	}
	return a, nil
}

// fullPath joins a storage-relative path to the adapter root, rejecting an
// unsafe root, traversal, and symlinks that resolve outside the root.
func (l *LocalAdapter) fullPath(path string, allowRoot bool) (string, error) {
	if l.rootErr != nil {
		return "", l.rootErr
	}
	fullPath, err := safepath.JoinUnderBase(l.basePath, path, allowRoot)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", path, err)
	}
	// JoinUnderBase is lexical only — a symlink planted under the base could
	// still redirect the operation (including Delete) outside the
	// destination root. Verify the resolved target stays under the resolved
	// base (resolving both sides tolerates bases that legitimately live
	// behind symlinks, e.g. /mnt/user fuse paths).
	if err := verifyNoSymlinkEscape(l.basePath, fullPath); err != nil {
		return "", err
	}
	return fullPath, nil
}

// verifyNoSymlinkEscape resolves the deepest existing ancestor of fullPath
// and rejects the operation when it lands outside the resolved base.
//
// This is static containment, not a TOCTOU-proof boundary: a same-host
// attacker who can swap a checked directory for a symlink between this check
// and the operation can still race it. Closing that would require an
// openat2/RESOLVE_BENEATH rework of every file op; for a single-admin LAN
// daemon where such an attacker already holds filesystem write access, the
// static check is the proportionate defence.
func verifyNoSymlinkEscape(basePath, fullPath string) error {
	resolvedBase, err := filepath.EvalSymlinks(basePath)
	if err != nil {
		// A missing base is left to the operation itself, which surfaces
		// the real "not found" error. Any other resolution failure (for
		// example a permission error or a symlink loop) fails closed: the
		// containment check cannot run, so the operation must not either.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("resolve destination root %q: %w", basePath, err)
	}
	p := fullPath
	for {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			rel, relErr := filepath.Rel(resolvedBase, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("path %q resolves outside the destination root via symlink", fullPath)
			}
			return nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return nil // nothing of the path exists yet — a fresh write
		}
		p = parent
	}
}

func (l *LocalAdapter) Write(path string, reader io.Reader) error {
	full, err := l.fullPath(path, false)
	if err != nil {
		return err
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0750); err != nil {
		// A full filesystem can reject directory creation before any data is
		// written — metadata blocks or inodes exhausted.
		if IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("create directories: %w", err)
	}
	// Write to a sibling temp file, then atomically rename into place. This
	// avoids leaving a partial file at `full` if Close() or Sync() fails, and
	// avoids the silent no-op of os.Remove on Windows when the file is still
	// open.
	tmp, err := os.CreateTemp(dir, ".vault-tmp-*")
	if err != nil {
		if IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	// io.Copy surfaces read errors too, and a source adapter can raise ENOSPC
	// of its own. Attribute the failure to this destination only when the
	// write side is what failed — otherwise the operator gets Unraid guidance
	// about the wrong volume.
	//
	// Wrapping tmp costs io.Copy's ReadFrom fast path, which is deliberate:
	// Vault's uploads are encrypted and/or compressed streams, so the source is
	// virtually never a plain *os.File and the fast path could not engage
	// anyway. Correct attribution is the entire point of the enriched message,
	// so it wins over an optimisation this path rarely reaches.
	dst := &writeFailTracker{w: tmp}
	if _, err := io.Copy(dst, reader); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		if dst.failed && IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("write file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		// Buffered writes are only guaranteed to reach the disk here, so a
		// full volume frequently surfaces at Sync rather than Copy.
		if IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("sync file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		if IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("close file: %w", err)
	}
	if err := os.Rename(tmpPath, full); err != nil {
		cleanupTmp()
		if IsNoSpace(err) {
			return NoSpaceError(dir, err)
		}
		return fmt.Errorf("rename file: %w", err)
	}
	return nil
}

func (l *LocalAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	return streamWriteFrom(l, path, open)
}

func (l *LocalAdapter) Read(path string) (io.ReadCloser, error) {
	return l.ReadContext(context.Background(), path)
}

func (l *LocalAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fullPath, err := l.fullPath(path, false)
	if err != nil {
		return nil, err
	}
	return os.Open(fullPath) // #nosec G304 — fullPath validated by safepath.JoinUnderBase in fullPath()
}

func (l *LocalAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	full, err := l.fullPath(p, false)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(full)
	if err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d, length=%d", offset, length)
	}
	if offset >= info.Size() {
		return nil, fmt.Errorf("offset %d at or past EOF (size=%d)", offset, info.Size())
	}
	f, err := os.Open(full) // #nosec G304 — fullPath validated by safepath.JoinUnderBase in fullPath()
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &rangeReader{Reader: io.LimitReader(f, length), closer: f}, nil
}

func (l *LocalAdapter) Delete(path string) error {
	fullPath, err := l.fullPath(path, false)
	if err != nil {
		return err
	}
	return os.Remove(fullPath)
}

func (l *LocalAdapter) List(prefix string) ([]FileInfo, error) {
	return l.ListContext(context.Background(), prefix)
}

func (l *LocalAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := l.fullPath(prefix, true)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []FileInfo
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, FileInfo{
			Path:    filepath.ToSlash(filepath.Join(prefix, e.Name())),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			IsDir:   e.IsDir(),
		})
	}
	return files, nil
}

func (l *LocalAdapter) Stat(path string) (FileInfo, error) {
	fullPath, err := l.fullPath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{
		Path:    path,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		IsDir:   info.IsDir(),
	}, nil
}

// TestConnection checks that the root is a writable directory by creating,
// writing and removing a uniquely named probe file. Every step's failure is
// reported, and an existing file is never overwritten.
func (l *LocalAdapter) TestConnection() error {
	if l.rootErr != nil {
		return l.rootErr
	}
	info, err := os.Stat(l.basePath)
	if err != nil {
		return fmt.Errorf("path not accessible: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", l.basePath)
	}
	// A uniquely named, exclusively created probe never overwrites an
	// existing file in the destination, unlike the fixed ".vault_test"
	// name used before.
	probe, err := createWriteProbe(l.basePath, ".vault_test-*")
	if err != nil {
		return fmt.Errorf("not writable: %w", err)
	}
	probePath := probe.Name()
	_, writeErr := probe.WriteString("test")
	closeErr := probe.Close()
	if err := removeWriteProbe(probePath); err != nil {
		return fmt.Errorf("remove write probe %s: %w", probePath, err)
	}
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("not writable: %w", err)
	}
	return nil
}

// GetCapacity reports the filesystem usage of the configured basePath
// via fsstat (statfs on Unix). Source is always "statfs" — local mounts
// always expose a real quota. The context is honoured before the syscall
// so a caller that has already cancelled its deadline does not pay for
// the kernel call.
func (l *LocalAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	if err := ctx.Err(); err != nil {
		return Capacity{}, err
	}
	if l.rootErr != nil {
		return Capacity{}, l.rootErr
	}
	u, err := fsstat.Stat(l.basePath)
	if err != nil {
		return Capacity{}, fmt.Errorf("local: %w", err)
	}
	total := int64(u.Total) //nolint:gosec // filesystem sizes fit in int64
	free := int64(u.Free)   //nolint:gosec // filesystem sizes fit in int64
	used := max(total-free, 0)
	return Capacity{
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  free,
		ProbedAt:   time.Now().UTC(),
		Source:     "statfs",
	}, nil
}

// RemoveEmptyDir removes dir if it is empty. os.Remove fails on a non-empty
// directory, which is the desired guard — callers use this to sweep parent
// directories left vacant after the last object under them is deleted.
func (l *LocalAdapter) RemoveEmptyDir(dir string) error {
	full, err := l.fullPath(dir, false)
	if err != nil {
		return err
	}
	return os.Remove(full)
}

var (
	_ Adapter       = (*LocalAdapter)(nil)
	_ ContextReader = (*LocalAdapter)(nil)
)

// writeFailTracker records whether an io.Copy failure came from the
// destination rather than the source, so a disk-full error is only blamed on
// the volume that actually filled.
type writeFailTracker struct {
	w      io.Writer
	failed bool
}

func (t *writeFailTracker) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		t.failed = true
	}
	return n, err
}
