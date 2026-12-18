package dedup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

// openProbeAdapter opens a local destination the way Disaster Recovery Step 1
// does: a bounded, read-only metadata probe over the operator's config.
func openProbeAdapter(t *testing.T, ctx context.Context, root string) storage.Adapter {
	t.Helper()
	cfg, _ := json.Marshal(map[string]string{"path": root})
	a, err := storage.NewAdapterWithOptions("local", string(cfg), storage.Options{MetadataProbeLimit: 1, MetadataProbeContext: ctx})
	if err != nil {
		t.Fatalf("open probe adapter: %v", err)
	}
	t.Cleanup(func() { storage.CloseAdapter(a) })
	return a
}

// writeGuard fails the test on any write to the storage under probe.
type writeGuard struct {
	storage.Adapter
	t *testing.T
}

func (g writeGuard) Write(p string, _ io.Reader) error {
	g.t.Errorf("probe wrote %s", p)
	return errors.New("write refused")
}

func (g writeGuard) WriteFrom(p string, _ func() (io.ReadCloser, error)) error {
	g.t.Errorf("probe wrote %s", p)
	return errors.New("write refused")
}

func (g writeGuard) Delete(p string) error {
	g.t.Errorf("probe deleted %s", p)
	return errors.New("delete refused")
}

// tree lists every file's path, size and mtime and every directory's path
// under root, to prove a probe wrote or deleted nothing. Directory mtimes are
// left out: NTFS updates them lazily after the files inside are written, so
// they can change with no probe write.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			out = append(out, p+"/")
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s|%d|%s", p, info.Size(), info.ModTime()))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(out)
	return out
}

func writeFile(t *testing.T, root, rel string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectRepositoryOnLocalStorage(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  bool
	}{
		{
			name: "deduplicated repository written by the engine",
			setup: func(t *testing.T, root string) {
				d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = d.Close() })
				cfg, _ := json.Marshal(map[string]string{"path": root})
				a, err := storage.NewAdapter("local", string(cfg))
				if err != nil {
					t.Fatal(err)
				}
				defer storage.CloseAdapter(a)
				r, err := InitRepo(d, a, 1, bytes.Repeat([]byte{0xee}, SecretSize))
				if err != nil {
					t.Fatalf("init repo: %v", err)
				}
				if _, err := r.Put([]byte("container appdata")); err != nil {
					t.Fatal(err)
				}
				if err := r.Flush(); err != nil {
					t.Fatal(err)
				}
				// Database snapshots share _vault with the repository.
				writeFile(t, root, "_vault/vault.db.20261201-020000.age")
			},
			want: true,
		},
		{
			name: "classic backups and database snapshots only",
			setup: func(t *testing.T, root string) {
				writeFile(t, root, "_vault/vault.db.20261201-020000.age")
				writeFile(t, root, "Appdata/plex/20261201-020000/plex.tar.zst")
			},
			want: false,
		},
		{
			name:  "empty storage",
			setup: func(*testing.T, string) {},
			want:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			before := tree(t, root)
			a := openProbeAdapter(t, t.Context(), root)

			got, err := DetectRepository(t.Context(), writeGuard{Adapter: a, t: t})
			if err != nil {
				t.Fatalf("DetectRepository: %v", err)
			}
			if got != tc.want {
				t.Fatalf("DetectRepository = %v, want %v", got, tc.want)
			}
			if after := tree(t, root); !slices.Equal(before, after) {
				t.Fatalf("probe changed the storage:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestDetectRepositoryUnreadableLocalStorage(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	root := t.TempDir()
	writeFile(t, root, "_vault/vault.db.20261201-020000.age")
	locked := filepath.Join(root, "_vault")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	got, err := DetectRepository(t.Context(), openProbeAdapter(t, t.Context(), root))
	if err == nil {
		t.Fatalf("DetectRepository = %v with no error on an unreadable repository root", got)
	}
	if storage.IsNotExist(err) {
		t.Fatalf("a permission error must not read as no repository: %v", err)
	}
}

// statAdapter answers Stat for a remote adapter: the probe goes through the
// Adapter interface, so every provider is covered by how its Stat reports.
type statAdapter struct {
	*FakeAdapter
	err error
}

func (s statAdapter) Stat(string) (storage.FileInfo, error) { return storage.FileInfo{}, s.err }

func TestDetectRepositoryThroughAdapterInterface(t *testing.T) {
	permission := errors.New("sftp: permission denied")
	cases := []struct {
		name    string
		statErr error
		want    bool
		wantErr error
	}{
		{name: "marker present", statErr: nil, want: true},
		{name: "marker missing", statErr: fmt.Errorf("s3: head: %w", fs.ErrNotExist), want: false},
		{name: "unreadable", statErr: permission, wantErr: permission},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DetectRepository(t.Context(), writeGuard{Adapter: statAdapter{NewFakeAdapter(), tc.statErr}, t: t})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("DetectRepository = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestDetectRepositoryHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := DetectRepository(ctx, statAdapter{NewFakeAdapter(), nil}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
