package storage

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func TestSFTPPoolReusesConnections(t *testing.T) {
	dials := 0
	p := newSFTPPool(2, func() (sftpConn, error) {
		dials++
		return &fakeSFTPConn{}, nil
	})
	c1, err := p.get()
	if err != nil {
		t.Fatal(err)
	}
	p.put(c1, nil) // healthy return
	c2, err := p.get()
	if err != nil {
		t.Fatal(err)
	}
	p.put(c2, nil)
	if dials != 1 {
		t.Errorf("dials = %d, want 1 (connection reused)", dials)
	}
}

func TestSFTPPoolDiscardsOnError(t *testing.T) {
	dials := 0
	p := newSFTPPool(2, func() (sftpConn, error) {
		dials++
		return &fakeSFTPConn{}, nil
	})
	c, _ := p.get()
	p.put(c, errSomeOpFailure) // returned with error => discarded
	c2, _ := p.get()
	p.put(c2, nil)
	if dials != 2 {
		t.Errorf("dials = %d, want 2 (broken conn discarded, new one dialed)", dials)
	}
	if !c.(*fakeSFTPConn).isClosed() {
		t.Error("broken connection should have been Closed")
	}
}

func TestSFTPPoolCloseAllClosesIdle(t *testing.T) {
	p := newSFTPPool(2, func() (sftpConn, error) { return &fakeSFTPConn{}, nil })
	c, _ := p.get()
	p.put(c, nil)
	p.closeAll()
	if !c.(*fakeSFTPConn).isClosed() {
		t.Error("closeAll should close idle connections")
	}
	// After close, get() returns an error so put() must not be called.
	if _, err := p.get(); err == nil {
		t.Error("get after closeAll must return an error")
	}
}

func TestSFTPPoolGetAfterCloseErrors(t *testing.T) {
	p := newSFTPPool(1, func() (sftpConn, error) { return &fakeSFTPConn{}, nil })
	p.closeAll()
	if _, err := p.get(); err == nil {
		t.Error("get after closeAll must return an error, not block or succeed")
	}
}

func TestSFTPPoolGetUnblocksOnClose(t *testing.T) {
	p := newSFTPPool(1, func() (sftpConn, error) { return &fakeSFTPConn{}, nil })
	if _, err := p.get(); err != nil { // hold the only slot, never return it
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { _, err := p.get(); errCh <- err }() // sem is full, so this waits
	// No sleep needed: closeAll unblocks get() whether it is already parked on
	// the semaphore (done fires) or reaches the select after close (done is
	// already closed). Either way the get must return promptly with an error.
	p.closeAll()
	select {
	case err := <-errCh:
		if err == nil {
			t.Error("blocked get must return an error after closeAll")
		}
	case <-time.After(2 * time.Second):
		t.Error("blocked get did not unblock after closeAll")
	}
}

func TestSFTPPoolCloseAllClosesActiveConnections(t *testing.T) {
	p := newSFTPPool(2, func() (sftpConn, error) { return &fakeSFTPConn{}, nil })
	c1, err := p.get()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := p.get()
	if err != nil {
		t.Fatal(err)
	}

	p.closeAll()

	fc1 := c1.(*fakeSFTPConn)
	fc2 := c2.(*fakeSFTPConn)
	if fc1.closeCount.Load() != 1 || fc2.closeCount.Load() != 1 {
		t.Fatalf("expected active connections closed once each, got c1=%d c2=%d",
			fc1.closeCount.Load(), fc2.closeCount.Load())
	}

	// Returning checked-out connections after closeAll must not double-close or block.
	p.put(c1, nil)
	p.put(c2, errSomeOpFailure)
	if fc1.closeCount.Load() != 1 || fc2.closeCount.Load() != 1 {
		t.Fatalf("expected no double-close on put after closeAll, got c1=%d c2=%d",
			fc1.closeCount.Load(), fc2.closeCount.Load())
	}
}

func TestSFTPPoolCloseAllDuringDialClosesNewConn(t *testing.T) {
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var dialedConn *fakeSFTPConn

	p := newSFTPPool(1, func() (sftpConn, error) {
		close(dialStarted)
		<-releaseDial
		dialedConn = &fakeSFTPConn{}
		return dialedConn, nil
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := p.get()
		errCh <- err
	}()

	<-dialStarted
	p.closeAll()
	close(releaseDial)

	err := <-errCh
	if !errors.Is(err, errSFTPPoolClosed) {
		t.Fatalf("get() error = %v, want errSFTPPoolClosed", err)
	}
	if dialedConn == nil || dialedConn.closeCount.Load() != 1 {
		t.Fatalf("conn dialed concurrently with closeAll should be closed once, got %+v", dialedConn)
	}
	if len(p.sem) != 0 {
		t.Errorf("semaphore leaked slot after closed dial: len=%d", len(p.sem))
	}
}

func TestSFTPReadCloserDoubleCloseIsIdempotent(t *testing.T) {
	handlers := sftp.InMemHandler()
	local, remote := net.Pipe()
	server := sftp.NewRequestServer(remote, handlers)
	go func() { _ = server.Serve() }()
	t.Cleanup(func() { _ = server.Close() })

	client, err := sftp.NewClientPipe(local, local, sftpClientOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	f, err := client.Create("/test.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	rf, err := client.Open("/test.txt")
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeSFTPConn{}
	p := newSFTPPool(1, func() (sftpConn, error) { return fc, nil })
	conn, err := p.get()
	if err != nil {
		t.Fatal(err)
	}

	rc := &sftpReadCloser{file: rf, pool: p, conn: conn}
	if err := rc.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	// Second Close must be a safe no-op and must not release the semaphore twice.
	_ = rc.Close()

	// Check out the single slot again and verify a second concurrent get blocks.
	c2, err := p.get()
	if err != nil {
		t.Fatalf("second get() error = %v", err)
	}
	acquired := make(chan struct{})
	go func() {
		c3, gerr := p.get()
		if gerr == nil {
			p.put(c3, nil)
		}
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("semaphore released twice on double Close()")
	case <-time.After(30 * time.Millisecond):
	}
	p.put(c2, nil)
	<-acquired
}

var errSomeOpFailure = errTest("op failed")

type errTest string

func (e errTest) Error() string { return string(e) }

type fakeSFTPConn struct{ closeCount atomic.Int32 }

func (f *fakeSFTPConn) Close() error   { f.closeCount.Add(1); return nil }
func (f *fakeSFTPConn) isClosed() bool { return f.closeCount.Load() > 0 }
