package storage

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// silentServer accepts one TCP connection and never writes to it. It returns
// the port and a channel that delivers the accepted server-side connection.
func silentServer(t *testing.T) (int, <-chan net.Conn) {
	t.Helper()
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
	return ln.Addr().(*net.TCPAddr).Port, accepted
}

// awaitClientClose fails the test unless the client closes its end of the
// accepted connection: the server's read returns once it does.
func awaitClientClose(t *testing.T, accepted <-chan net.Conn) {
	t.Helper()
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the capacity check never connected")
	}
	defer conn.Close()
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the timed-out capacity check kept its connection open")
	}
}

// A capacity check against an SMB server that accepts the connection and then
// says nothing ends at the caller's deadline and closes the connection, so
// each timed-out refresh does not leave a session behind (#908).
func TestSMBGetCapacityEndsAtDeadlineOnSilentServer(t *testing.T) {
	t.Parallel()
	port, accepted := silentServer(t)
	a, err := NewSMBAdapter(SMBConfig{Host: "127.0.0.1", Port: port, User: "u", Password: "p", Share: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := a.GetCapacity(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("GetCapacity after the deadline = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GetCapacity kept running after its deadline")
	}
	awaitClientClose(t, accepted)
}

// Once the session is up, an unanswered Statfs also ends with the caller's
// context, and the share and session it opened are closed (#908).
func TestSMBGetCapacityStatfsEndsWithContext(t *testing.T) {
	t.Parallel()
	a, share, sess := newFakeSMB(t, "")
	stalling := &stallingSMBShare{fakeSMBShare: share, reached: make(chan struct{})}
	a.connectFn = func() (smbShare, smbSession, error) { return stalling, sess, nil }
	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)
	go func() {
		_, err := a.GetCapacity(ctx)
		done <- err
	}()
	<-stalling.reached
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GetCapacity after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GetCapacity kept running after its context ended")
	}
	if share.umounts != 1 || sess.logoffs != 1 {
		t.Fatalf("session left open: umounts=%d logoffs=%d", share.umounts, sess.logoffs)
	}
}

// bindRecorder is a fake go-smb2 session that remembers the context it is
// bound to and the context Mount ran under.
type bindRecorder struct {
	ctx     context.Context
	mountCh *context.Context
	err     error
}

func (b bindRecorder) WithContext(ctx context.Context) bindRecorder {
	b.ctx = ctx
	return b
}

func (b bindRecorder) Mount(string, ...smb2.MountOption) (*smb2.Share, error) {
	*b.mountCh = b.ctx
	return nil, b.err
}

func TestMountWithContextBindsSessionAndMount(t *testing.T) {
	type key struct{}
	callerCtx := context.WithValue(context.Background(), key{}, "caller")
	dialCtx := context.WithValue(callerCtx, key{}, "dial")

	for _, mountErr := range []error{nil, errors.New("STATUS_BAD_NETWORK_NAME")} {
		var mountedUnder context.Context
		session, _, err := mountWithContext(callerCtx, dialCtx, bindRecorder{mountCh: &mountedUnder, err: mountErr}, "backups")
		if !errors.Is(err, mountErr) {
			t.Fatalf("mount error = %v, want %v", err, mountErr)
		}
		if got := mountedUnder.Value(key{}); got != "dial" {
			t.Fatalf("Mount ran under %v, want the dial context", got)
		}
		// Logoff uses the returned session's context: it must be the caller's,
		// on success and on a failed mount alike.
		if got := session.ctx.Value(key{}); got != "caller" {
			t.Fatalf("returned session bound to %v, want the caller's context", got)
		}
	}
}
