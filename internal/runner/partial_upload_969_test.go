package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

// poolAdapter behaves like the SFTP adapter: once closed, every call fails,
// as its connection pool refuses work. All instances share one store.
type poolAdapter struct {
	*dedup.FakeAdapter
	mu     sync.Mutex
	closed bool
	// onWrite, when set, runs instead of a normal write of that file.
	onWrite func(a *poolAdapter, path string, open func() (io.ReadCloser, error)) error
}

var errPoolClosed = errors.New("sftp: connection pool closed")

func (a *poolAdapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	return nil
}

func (a *poolAdapter) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

func (a *poolAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	if a.isClosed() {
		return errPoolClosed
	}
	if a.onWrite != nil {
		return a.onWrite(a, path, open)
	}
	return a.FakeAdapter.WriteFrom(path, open)
}

func (a *poolAdapter) Delete(path string) error {
	if a.isClosed() {
		return errPoolClosed
	}
	if _, err := a.FakeAdapter.Stat(path); err != nil {
		return err
	}
	return a.FakeAdapter.Delete(path)
}

// A cancel during an item's upload removes every file that item's upload
// wrote, the interrupted partial file included, even on an adapter the
// cancel has closed; items already delivered stay (#969).
func TestCancelledUploadLeavesNoPartialFile(t *testing.T) {
	f := newRunFolderFixture(t, "sftp-job")
	store := dedup.NewFakeAdapter()
	delivered := "sftp-job/run/small/data.tar"
	if err := store.Write(delivered, strings.NewReader("small")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var opened []*poolAdapter
	open := func() (storage.Adapter, error) {
		a := &poolAdapter{FakeAdapter: store}
		if len(opened) == 0 {
			// The upload's own adapter: big.tar is cut off part-way by a
			// cancel, which closes the adapter before the write returns.
			a.onWrite = func(a *poolAdapter, path string, src func() (io.ReadCloser, error)) error {
				if !strings.HasSuffix(path, "big.tar") {
					return a.FakeAdapter.WriteFrom(path, src)
				}
				if err := a.FakeAdapter.Write(path, strings.NewReader("part")); err != nil {
					return err
				}
				cancel()
				for !a.isClosed() {
					runtimeGosched()
				}
				return errPoolClosed
			}
		}
		opened = append(opened, a)
		return a, nil
	}

	stage := t.TempDir()
	for name, body := range map[string]string{"a.tar": "first file", "big.tar": "the big one"} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.r.uploadStagedFilesTo(ctx, open, f.runID, stage, f.dest, "sftp-job/run/big", false, "", "none", "folder", "big", 1)
	if err == nil {
		t.Fatal("upload succeeded; want the cancel to fail it")
	}

	for _, p := range []string{"sftp-job/run/big/big.tar", "sftp-job/run/big/a.tar"} {
		if _, statErr := store.Stat(p); statErr == nil {
			t.Errorf("%s is still on the Destination; want the interrupted item's files removed", p)
		}
	}
	if _, statErr := store.Stat(delivered); statErr != nil {
		t.Errorf("delivered item: %v; want it kept", statErr)
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "Removed 2 partial file(s) of big") {
		t.Fatalf("run log = %q; want the removed partial files logged", logs)
	}
}

// The cleanup of a failed upload starts when the upload has closed its adapter,
// which can otherwise keep the folder in use (#1101).
func TestFailedUploadClosesBeforeCleanup(t *testing.T) {
	f := newRunFolderFixture(t, "drive-job")
	store := dedup.NewFakeAdapter()
	var opened []*poolAdapter
	open := func() (storage.Adapter, error) {
		a := &poolAdapter{FakeAdapter: store}
		if len(opened) == 0 {
			a.onWrite = func(*poolAdapter, string, func() (io.ReadCloser, error)) error { return errors.New("no space") }
		} else if !opened[0].isClosed() {
			t.Error("the cleanup started while the upload held its adapter")
		}
		opened = append(opened, a)
		return a, nil
	}
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "a.tar"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.uploadStagedFilesTo(t.Context(), open, f.runID, stage, f.dest, "drive-job/run/a", false, "", "none", "folder", "a", 1); err == nil {
		t.Fatal("want the upload to fail")
	}
	if len(opened) != 2 {
		t.Errorf("%d adapters opened, want one for the upload and one for the cleanup", len(opened))
	}
}

func runtimeGosched() { runtime.Gosched() }

func TestCleanupPartialUploadsEdges(t *testing.T) {
	f := newRunFolderFixture(t, "edge-job")
	// A file the interrupted upload never created needs nothing and logs nothing.
	empty := func() (storage.Adapter, error) { return &poolAdapter{FakeAdapter: dedup.NewFakeAdapter()}, nil }
	f.r.cleanupPartialUploads(empty, f.runID, "ghost", "edge-job/run/ghost", map[string]string{"never.tar": ""})
	// An adapter that cannot be opened is logged.
	broken := func() (storage.Adapter, error) { return nil, errors.New("dial tcp: connection refused") }
	f.r.cleanupPartialUploads(broken, f.runID, "lost", "edge-job/run/lost", map[string]string{"x.tar": ""})
	// A delete that fails is logged.
	refusing := func() (storage.Adapter, error) { return c458DeleteFailAdapter{}, nil }
	f.r.cleanupPartialUploads(refusing, f.runID, "stuck", "edge-job/run/stuck", map[string]string{"y.tar": ""})

	logs := f.runLogText(t)
	if strings.Contains(logs, "ghost") {
		t.Errorf("run log = %q; want nothing for a file that was never written", logs)
	}
	for _, want := range []string{"warn: Could not remove the partial upload of lost", "warn: Could not remove 1 partial file(s) of stuck"} {
		if !strings.Contains(logs, want) {
			t.Errorf("run log = %q; want %q", logs, want)
		}
	}
}

// hangingDeleteAdapter is an SFTP server that accepts the connection and
// then never answers a remove; closing the adapter is what ends the call.
type hangingDeleteAdapter struct {
	storage.Adapter
	closed chan struct{}
	once   sync.Once
}

func (a *hangingDeleteAdapter) Delete(string) error {
	<-a.closed
	return errPoolClosed
}

func (a *hangingDeleteAdapter) Close() error {
	a.once.Do(func() { close(a.closed) })
	return nil
}

// The partial-upload cleanup stops at its deadline by closing its adapter,
// so a Destination that stops answering cannot hold the run's locks.
func TestPartialUploadCleanupStopsAtItsDeadline(t *testing.T) {
	f := newRunFolderFixture(t, "hang-up")
	hang := &hangingDeleteAdapter{closed: make(chan struct{})}
	open := func() (storage.Adapter, error) { return hang, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.r.removePartialUploads(ctx, open, f.runID, "big", "hang-up/run/big", map[string]string{"a.tar": "", "b.tar": ""})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("partial-upload cleanup did not stop at its deadline")
	}
	if logs := f.runLogText(t); !strings.Contains(logs, "warn: Could not remove 2 partial file(s) of big") {
		t.Fatalf("run log = %q; want the stopped cleanup logged", logs)
	}
}
