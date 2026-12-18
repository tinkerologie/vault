package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A capacity refresh of an SMB server that accepts the connection and then
// says nothing answers 504 when the probe deadline passes, returns, and drops
// the connection, so repeated refreshes do not pile up sessions (#908).
func TestRefreshCapacitySMBTimeoutClosesTheConnection(t *testing.T) {
	t.Parallel()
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
	cfg, _ := json.Marshal(map[string]any{
		"host": "127.0.0.1", "port": ln.Addr().(*net.TCPAddr).Port,
		"user": "u", "password": "p", "share": "s",
	})
	id, err := h.db.CreateStorageDestination(db.StorageDestination{Name: "silent-smb", Type: "smb", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	idStr := strconv.FormatInt(id, 10)
	req := reqWithID(http.MethodPost, "/storage/"+idStr+"/capacity-check", idStr, nil)
	ctx, cancel := context.WithTimeout(req.Context(), 300*time.Millisecond)
	defer cancel()
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()

	returned := make(chan struct{})
	go func() {
		h.RefreshCapacity(w, req)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the capacity refresh kept running after its deadline")
	}
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504; body %s", w.Code, w.Body.String())
	}

	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh never connected")
	}
	defer conn.Close()
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn) // returns once the refresh closes its end
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the timed-out refresh kept its connection open")
	}
}
