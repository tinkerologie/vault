package engine

import (
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
)

// A libvirtd at its client limit leaves new connections waiting without an
// answer. The handshake must give up and close the socket, not go on forever
// with a reader that retries the expired read as fast as it can (#1070).
func TestLibvirtHandshakeGivesUpWithoutAnAnswer(t *testing.T) {
	dir, err := os.MkdirTemp("", "lv") // short enough for a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sock, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	uri, err := url.Parse(string(libvirt.QEMUSystem))
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := openLibvirt(sock, uri, 50*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a handshake without an answer succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake did not end after its timeout")
	}
	// The server sees the end of the connection once Vault has let go of it.
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, server); err != nil {
		t.Fatalf("the connection is still open: %v", err)
	}
}
