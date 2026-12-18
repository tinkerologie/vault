package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// postDetectDedup posts an unsaved local destination to the Disaster Recovery
// dedup probe (#900).
func postDetectDedup(t *testing.T, h *StorageHandler, ctx context.Context, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/detect-dedup", bytes.NewReader(raw)).WithContext(ctx)
	w := httptest.NewRecorder()
	h.DetectDedup(w, req)
	return w
}

func localBody(path string) map[string]string {
	cfg, _ := json.Marshal(map[string]string{"path": path})
	return map[string]string{"type": "local", "config": string(cfg)}
}

// snapshotTree records every path, size and mtime under root.
func snapshotTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s|%d|%s", p, info.Size(), info.ModTime()))
		return nil
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}
	return out
}

func TestDetectDedupReportsWhatTheStorageHolds(t *testing.T) {
	h, destID := newDedupStorageHandler(t, true)
	dest, err := h.db.GetStorageDestination(destID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal([]byte(dest.Config), &cfg)

	classic := t.TempDir()
	if err := os.MkdirAll(filepath.Join(classic, "_vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(classic, "_vault", "vault.db.20261201-020000.age"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		root string
		want bool
	}{
		{"deduplicated", cfg.Path, true},
		{"classic", classic, false},
		{"empty", t.TempDir(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshotTree(t, tc.root)
			w := postDetectDedup(t, h, t.Context(), localBody(tc.root))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
			}
			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp["dedup_repository"] != tc.want {
				t.Fatalf("dedup_repository = %v, want %v", resp["dedup_repository"], tc.want)
			}
			if after := snapshotTree(t, tc.root); !slices.Equal(before, after) {
				t.Fatalf("the probe changed the storage:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestDetectDedupUnreadableStorageIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission")
	}
	h, _ := newDedupStorageHandler(t, false)
	root := t.TempDir()
	locked := filepath.Join(root, "_vault")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	w := postDetectDedup(t, h, t.Context(), localBody(root))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if _, decided := resp["dedup_repository"]; decided || resp["error"] == "" {
		t.Fatalf("an unreadable storage must report an error, not a guess: %s", w.Body.String())
	}
}

func TestDetectDedupTimesOut(t *testing.T) {
	h, _ := newDedupStorageHandler(t, false)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	w := postDetectDedup(t, h, ctx, localBody(t.TempDir()))
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body %s", w.Code, w.Body.String())
	}
}

func TestDetectDedupRejectsBadRequests(t *testing.T) {
	h, _ := newDedupStorageHandler(t, false)
	sftp, _ := json.Marshal(map[string]any{"host": "nas", "user": "u", "password": "••••••••", "base_path": "/b"})
	for _, tc := range []struct {
		name string
		body any
		want int
	}{
		{"no type", map[string]string{"config": "{}"}, http.StatusBadRequest},
		{"unknown type", map[string]string{"type": "bogus", "config": "{}"}, http.StatusBadRequest},
		{"unsafe local root", localBody("/etc"), http.StatusBadRequest},
		{"masked secret without a saved row", map[string]string{"type": "sftp", "config": string(sftp)}, http.StatusBadRequest},
		{"unknown saved row", map[string]any{"id": 9999, "type": "local", "config": "{}"}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := postDetectDedup(t, h, t.Context(), tc.body); w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body %s", w.Code, tc.want, w.Body.String())
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/detect-dedup", bytes.NewReader([]byte("{bad")))
	w := httptest.NewRecorder()
	h.DetectDedup(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON status = %d", w.Code)
	}
}

// Re-checking the wizard's own connection after an edit uses its stored
// secrets, under the same rule as Test connection.
func TestDetectDedupChecksAnEditOfASavedRow(t *testing.T) {
	h, _ := newDedupStorageHandler(t, false)
	root := t.TempDir()
	id, err := h.db.CreateStorageDestination(db.StorageDestination{Name: "dr", Type: "local", Config: localBody(root)["config"]})
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	w := postDetectDedup(t, h, t.Context(), map[string]any{"id": id, "type": "local", "config": localBody(other)["config"]})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
	}

	// A masked secret cannot follow the row to another destination.
	moved, _ := json.Marshal(map[string]any{"host": "nas", "user": "u", "password": "••••••••", "base_path": "/b"})
	w = postDetectDedup(t, h, t.Context(), map[string]any{"id": id, "type": "sftp", "config": string(moved)})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("moved masked secret: status = %d, want 400; body %s", w.Code, w.Body.String())
	}
}

// A probe of a server that accepts the connection and then says nothing
// answers 504 and drops the connection when it gives up, so retrying a hung
// server does not pile up sockets and goroutines (#900).
func TestDetectDedupTimeoutClosesTheConnection(t *testing.T) {
	h, _ := newDedupStorageHandler(t, false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	cfg, _ := json.Marshal(map[string]any{"host": "127.0.0.1", "port": port, "user": "u", "password": "p", "base_path": "/"})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	w := postDetectDedup(t, h, ctx, map[string]string{"type": "sftp", "config": string(cfg)})
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body %s", w.Code, w.Body.String())
	}
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the probe never connected")
	}
	defer conn.Close()
	closed := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, conn) // returns once the probe closes its end
		closed <- err
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the timed-out probe kept its connection open")
	}
}
