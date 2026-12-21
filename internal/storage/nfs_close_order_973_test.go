package storage

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// syncBuffer is a log sink safe to write from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeNFSMount stands in for mount(8)/umount(8). It records every unmount
// attempt and answers EBUSY, as umount does, while the test holds a file
// handle open on the mount.
type fakeNFSMount struct {
	handles  atomic.Int32
	mu       sync.Mutex
	attempts []bool // one per unmount attempt: true when it was refused as busy
	logs     *syncBuffer
}

func installFakeNFSMount(t *testing.T) *fakeNFSMount {
	t.Helper()
	waitNFSCleanupIdle(t)
	f := &fakeNFSMount{logs: &syncBuffer{}}
	origMount, origUnmount := mountExport, unmountExport
	log.SetOutput(f.logs)
	t.Cleanup(func() {
		waitNFSCleanupIdle(t)
		mountExport, unmountExport = origMount, origUnmount
		log.SetOutput(os.Stderr)
		pendingNFSMu.Lock()
		pendingNFSUnmounts = nil
		pendingNFSMu.Unlock()
	})
	mountExport = func(...string) ([]byte, error) { return nil, errors.New("mount refused in test") }
	unmountExport = func(string) error {
		busy := f.handles.Load() > 0
		f.mu.Lock()
		f.attempts = append(f.attempts, busy)
		f.mu.Unlock()
		if busy {
			return errors.New("exit status 16")
		}
		return nil
	}
	return f
}

func (f *fakeNFSMount) unmounts() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.attempts...)
}

// assertCleanUnmount checks the mount was unmounted exactly once, never while
// busy, and that no unmount warning was logged.
func (f *fakeNFSMount) assertCleanUnmount(t *testing.T, a *NFSAdapter) {
	t.Helper()
	waitNFSCleanupIdle(t)
	if got := f.unmounts(); len(got) != 1 || got[0] {
		t.Errorf("unmount attempts (true = refused as busy) = %v; want one that succeeded", got)
	}
	if logs := f.logs.String(); strings.Contains(logs, "nfs unmount") {
		t.Errorf("log = %q; want no unmount warning", logs)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mounted {
		t.Error("share still mounted after the last operation ended")
	}
}

// A cancel closes the upload's adapter while a write still holds a file
// open on the mount (#973). The unmount waits for the write to end instead of
// failing as busy and logging a warning.
func TestNFSCloseDuringWriteUnmountsOnceTheWriteEnds(t *testing.T) {
	f := installFakeNFSMount(t)
	a, _ := newPreMountedNFSAdapter(t)

	pr, pw := io.Pipe()
	// The write's file handle is open until its source ends: the local
	// write closes the file before it returns.
	f.handles.Add(1)
	src := &endNotifyingReader{Reader: pr, end: sync.OnceFunc(func() { f.handles.Add(-1) })}
	done := make(chan error, 1)
	go func() { done <- a.Write("item/data.tar", src) }()
	if _, err := pw.Write([]byte("first bytes")); err != nil {
		t.Fatal(err)
	}

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := f.unmounts(); len(got) != 0 {
		t.Fatalf("unmount attempts while the write runs = %v; want none", got)
	}

	_ = pw.CloseWithError(errors.New("upload cancelled"))
	<-done
	f.assertCleanUnmount(t, a)
}

// endNotifyingReader calls end once its source returns an error or EOF.
type endNotifyingReader struct {
	io.Reader
	end func()
}

func (r *endNotifyingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		r.end()
	}
	return n, err
}

// A reader the adapter handed out holds the mount until it is closed.
func TestNFSCloseWithAnOpenReaderUnmountsWhenItCloses(t *testing.T) {
	f := installFakeNFSMount(t)
	a, dir := newPreMountedNFSAdapter(t)
	if err := os.WriteFile(dir+"/data.tar", []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func() (io.ReadCloser, error){
		func() (io.ReadCloser, error) { return a.Read("data.tar") },
		func() (io.ReadCloser, error) { return a.ReadRange("data.tar", 1, 3) },
	} {
		rc, err := open()
		if err != nil {
			t.Fatal(err)
		}
		f.handles.Add(1)
		if err := a.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := f.unmounts(); len(got) != 0 {
			t.Fatalf("unmount attempts with a reader open = %v; want none", got)
		}
		f.handles.Add(-1)
		_ = rc.Close()
		_ = rc.Close() // a second Close must not release the mount twice
		f.assertCleanUnmount(t, a)

		// Re-arm for the next reader kind.
		f.mu.Lock()
		f.attempts = nil
		f.mu.Unlock()
		a, dir = newPreMountedNFSAdapter(t)
		if err := os.WriteFile(dir+"/data.tar", []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// An unmount that genuinely fails, with nothing of Vault's open, still warns.
func TestNFSCloseStillWarnsWhenTheUnmountFails(t *testing.T) {
	f := installFakeNFSMount(t)
	a, _ := newPreMountedNFSAdapter(t)
	f.handles.Add(1) // held by something outside the adapter
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if logs := f.logs.String(); !strings.Contains(logs, "nfs unmount") {
		t.Fatalf("log = %q; want the failed unmount warned", logs)
	}
	f.handles.Add(-1)
}

// Close can overtake an operation's mount call while another operation is
// still writing. The overtaken call is refused, and the mount stays until the
// write ends rather than being unmounted under it.
func TestNFSCloseOvertakingAMountCallWaitsForTheWrite(t *testing.T) {
	f := installFakeNFSMount(t)
	a, _ := newPreMountedNFSAdapter(t)

	pr, pw := io.Pipe()
	f.handles.Add(1)
	src := &endNotifyingReader{Reader: pr, end: sync.OnceFunc(func() { f.handles.Add(-1) })}
	wrote := make(chan error, 1)
	go func() { wrote <- a.Write("item/data.tar", src) }()
	if _, err := pw.Write([]byte("first bytes")); err != nil {
		t.Fatal(err)
	}

	// Hold the mount lock so the next operation's mount call waits in flight.
	a.mu.Lock()
	statted := make(chan error, 1)
	go func() { _, err := a.Stat("item"); statted <- err }()
	for {
		a.stateMu.Lock()
		waiting := a.mounting > 0
		a.stateMu.Unlock()
		if waiting {
			break
		}
		runtime.Gosched()
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	a.mu.Unlock()
	if err := <-statted; !errors.Is(err, errNFSClosed) {
		t.Fatalf("overtaken Stat = %v; want errNFSClosed", err)
	}
	if got := f.unmounts(); len(got) != 0 {
		t.Fatalf("unmount attempts while the write runs = %v; want none", got)
	}

	_ = pw.CloseWithError(errors.New("upload cancelled"))
	<-wrote
	f.assertCleanUnmount(t, a)
}

// A read that fails hands out no reader, so it does not hold the mount: a
// Close right after it unmounts at once.
func TestNFSFailedReadDoesNotHoldTheMount(t *testing.T) {
	f := installFakeNFSMount(t)
	a, _ := newPreMountedNFSAdapter(t)
	if _, err := a.Read("missing.tar"); err == nil {
		t.Fatal("Read of a missing file succeeded")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.assertCleanUnmount(t, a)
}

// When the last operation ends after a Close, another operation can start on
// the adapter before the deferred unmount runs (a cancelled run's next upload
// worker). The unmount must not run under that operation's open file: it is
// left to that operation, which unmounts when it ends.
func TestNFSDeferredUnmountDoesNotRunUnderALateOperation(t *testing.T) {
	f := installFakeNFSMount(t)
	mountExport = func(...string) ([]byte, error) { return nil, nil }
	for range 30 {
		f.mu.Lock()
		f.attempts = nil
		f.mu.Unlock()
		a, _ := newPreMountedNFSAdapter(t)

		startWrite := func() (*io.PipeWriter, chan error) {
			pr, pw := io.Pipe()
			f.handles.Add(1)
			src := &endNotifyingReader{Reader: pr, end: sync.OnceFunc(func() { f.handles.Add(-1) })}
			done := make(chan error, 1)
			go func() { done <- a.Write("item/data.tar", src) }()
			return pw, done
		}
		waitState := func(ok func() bool) {
			for {
				a.stateMu.Lock()
				done := ok()
				a.stateMu.Unlock()
				if done {
					return
				}
				runtime.Gosched()
			}
		}

		pwA, doneA := startWrite()
		if _, err := pwA.Write([]byte("first bytes")); err != nil {
			t.Fatal(err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Hold the mount lock so the deferred unmount waits after A ends,
		// then let B start on the adapter.
		a.mu.Lock()
		_ = pwA.CloseWithError(errors.New("upload cancelled"))
		waitState(func() bool { return a.inUse == 0 })
		pwB, doneB := startWrite()
		waitState(func() bool { return a.inUse == 1 && a.mounting == 1 })
		a.mu.Unlock()
		if _, err := pwB.Write([]byte("late bytes")); err != nil {
			t.Fatal(err)
		}
		<-doneA
		_ = pwB.CloseWithError(errors.New("upload cancelled"))
		<-doneB
		_ = a.Close()
		waitNFSCleanupIdle(t)
		for _, busy := range f.unmounts() {
			if busy {
				t.Fatalf("unmount attempts (true = refused as busy) = %v; want none while B writes", f.unmounts())
			}
		}
	}
	if logs := f.logs.String(); strings.Contains(logs, "nfs unmount") {
		t.Fatalf("log = %q; want no unmount warning", logs)
	}
}
