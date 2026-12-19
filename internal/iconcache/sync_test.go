package iconcache

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func listOf(srcs ...Source) func(context.Context) ([]Source, error) {
	return func(context.Context) ([]Source, error) { return srcs, nil }
}

// A failed fetch is remembered: later syncs skip it until the failure
// memory expires, then try again.
func TestSyncRemembersFailuresUntilTheTTLExpires(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("<html>not an icon</html>"))
	}))
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	f := New(t.TempDir(), listOf(Source{Name: "app", URL: srv.URL}), allowOnly(srv), trusting(srv),
		withClock(func() time.Time { return now }))

	f.Sync(context.Background())
	f.Sync(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("after two syncs the failing URL was fetched %d times, want 1", hits.Load())
	}
	now = now.Add(negativeTTL - time.Second)
	f.Sync(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("a failure was retried before its TTL expired (%d fetches)", hits.Load())
	}
	now = now.Add(2 * time.Second)
	f.Sync(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("after the TTL the failing URL was fetched %d times in total, want 2", hits.Load())
	}
}

// A changed icon URL is a new attempt, even while the old one is remembered
// as failed.
func TestSyncRetriesWhenTheIconURLChanges(t *testing.T) {
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	src := Source{Name: "app", URL: srv.URL + "/bad"}
	f := New(dir, func(context.Context) ([]Source, error) { return []Source{src}, nil }, allowOnly(srv), trusting(srv))
	f.Sync(context.Background())
	src.URL = srv.URL + "/good.png"
	f.Sync(context.Background())
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "app-icon.png" {
		t.Fatalf("cache holds %v, want app-icon.png from the new URL", names)
	}
}

func TestSyncBoundsConcurrentFetches(t *testing.T) {
	var inFlight, peak atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = w.Write(pngIcon)
	}))
	var srcs []Source
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		srcs = append(srcs, Source{Name: n, URL: srv.URL + "/" + n + ".png"})
	}
	dir := t.TempDir()
	f := New(dir, listOf(srcs...), allowOnly(srv), trusting(srv))
	f.Sync(context.Background())

	if got := len(dirNames(t, dir)); got != len(srcs) {
		t.Fatalf("cached %d icons, want %d", got, len(srcs))
	}
	if p := peak.Load(); p > maxConcurrentFetches || p < 2 {
		t.Errorf("peak concurrent fetches = %d, want between 2 and %d", p, maxConcurrentFetches)
	}
}

// Containers that already have an icon, locally or in the cache, and
// sources with no URL are not fetched.
func TestSyncSkipsContainersThatNeedNoFetch(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	f := New(dir, listOf(
		Source{Name: "local", URL: srv.URL + "/l.png"},
		Source{Name: "cached", URL: srv.URL + "/c.png"},
		Source{Name: "nourl", URL: ""},
		Source{Name: "../escape", URL: srv.URL + "/e.png"},
		Source{Name: "fresh", URL: srv.URL + "/f.png"},
	), allowOnly(srv), trusting(srv), WithSkip(func(name string) bool { return name == "local" }))
	if err := f.fetch(context.Background(), Source{Name: "cached", URL: srv.URL + "/c.png"}); err != nil {
		t.Fatalf("seeding the cached icon: %v", err)
	}
	hits.Store(0)
	f.Sync(context.Background())

	if hits.Load() != 1 {
		t.Errorf("server got %d requests, want 1 (only fresh)", hits.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "fresh-icon.png")); err != nil {
		t.Errorf("fresh icon not cached: %v", err)
	}
}

// Logs name the container and host but never the URL's path or query,
// which can carry tokens.
func TestSyncLogsFailuresWithoutTheURL(t *testing.T) {
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html></html>"))
	}))
	var buf bytes.Buffer
	var mu sync.Mutex
	prev, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }))
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(prevFlags) })

	New(t.TempDir(), listOf(
		Source{Name: "app", URL: srv.URL + "/secret-path/icon.png?token=hunter2"},
		Source{Name: "blocked", URL: "https://127.0.0.1:1/p?token=hunter2"},
	), allowOnly(srv), trusting(srv)).Sync(context.Background())

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if !strings.Contains(out, `"app"`) {
		t.Errorf("log does not name the container: %q", out)
	}
	if strings.Contains(out, "hunter2") || strings.Contains(out, "secret-path") {
		t.Errorf("log leaks the URL's path or query: %q", out)
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestSyncToleratesASourceError(t *testing.T) {
	f := New(t.TempDir(), func(context.Context) ([]Source, error) { return nil, errors.New("docker down") })
	f.Sync(context.Background()) // must not panic or block
	var nilF *Fetcher
	nilF.Sync(context.Background())
}

// Run syncs straight away, again on each interval, and returns when its
// context ends.
func TestRunSyncsUntilCancelled(t *testing.T) {
	var calls atomic.Int32
	f := New(t.TempDir(), func(context.Context) ([]Source, error) {
		calls.Add(1)
		return nil, nil
	}, withInterval(10*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if calls.Load() < 3 {
		t.Errorf("Run synced %d times, want at least 3", calls.Load())
	}
}

func TestSyncStopsWhenCancelled(t *testing.T) {
	started := make(chan struct{}, 16)
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	var srcs []Source
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		srcs = append(srcs, Source{Name: n, URL: srv.URL + "/" + n})
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := New(t.TempDir(), listOf(srcs...), allowOnly(srv), trusting(srv))
	done := make(chan struct{})
	go func() { f.Sync(ctx); close(done) }()
	for range maxConcurrentFetches {
		<-started
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Sync did not return after cancel")
	}
	if hits.Load() != maxConcurrentFetches {
		t.Errorf("server got %d requests, want only the %d already running", hits.Load(), maxConcurrentFetches)
	}

	// A cancelled sync is no failure: nothing is remembered.
	if len(f.failed) != 0 {
		t.Errorf("cancelled fetches were remembered as failures: %v", f.failed)
	}
}

func TestSyncReportsAnUnusableCacheDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	New(file, listOf(Source{Name: "app", URL: srv.URL}), allowOnly(srv), trusting(srv)).Sync(context.Background())
	if hits.Load() != 0 {
		t.Errorf("fetched %d icons with no usable cache directory", hits.Load())
	}
	if New(filepath.Join(file, "sub"), nil).cachedFrom("app", "https://example/a.png") {
		t.Error("cached reported an icon in a missing directory")
	}
}

// gifIcon is a GIF, so a refetch from a new URL can be told apart from the
// PNG it replaces.
var gifIcon = append([]byte("GIF89a"), bytes.Repeat([]byte{1}, 32)...)

// An edited icon URL, or a reused container name, replaces the cached icon:
// the cache serves only an icon fetched from the container's current URL.
func TestSyncRefetchesWhenTheCachedIconsURLChanges(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/new.gif" {
			_, _ = w.Write(gifIcon)
			return
		}
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	src := Source{Name: "app", URL: srv.URL + "/old.png"}
	f := New(dir, func(context.Context) ([]Source, error) { return []Source{src}, nil }, allowOnly(srv), trusting(srv))

	f.Sync(context.Background())
	f.Sync(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("an unchanged URL was fetched %d times, want 1", hits.Load())
	}

	src.URL = srv.URL + "/new.gif"
	f.Sync(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("after the URL changed the server got %d requests in total, want 2", hits.Load())
	}
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "app-icon.gif" {
		t.Fatalf("cache holds %v, want only app-icon.gif from the new URL", names)
	}
	got, err := os.ReadFile(filepath.Join(dir, "app-icon.gif"))
	if err != nil || !bytes.Equal(got, gifIcon) {
		t.Fatalf("cached icon = %d bytes, %v; want the new URL's GIF", len(got), err)
	}
}

// The icon of a container that no longer exists, or no longer has an icon
// URL, leaves the cache, so a later container with the same name cannot
// show it.
func TestSyncPrunesIconsOfContainersThatAreGone(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	srcs := []Source{
		{Name: "keep", URL: srv.URL + "/k.png"},
		{Name: "gone", URL: srv.URL + "/g.png"},
		{Name: "nourl", URL: srv.URL + "/n.png"},
	}
	f := New(dir, func(context.Context) ([]Source, error) { return srcs, nil }, allowOnly(srv), trusting(srv))
	f.Sync(context.Background())
	if got := len(dirNames(t, dir)); got != 3 {
		t.Fatalf("cached %d icons, want 3", got)
	}

	srcs = []Source{srcs[0], {Name: "nourl", URL: ""}}
	f.Sync(context.Background())
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "keep-icon.png" {
		t.Fatalf("cache holds %v, want only keep-icon.png", names)
	}
	if hits.Load() != 3 {
		t.Errorf("server got %d requests, want 3: the kept icon is not refetched", hits.Load())
	}
	if all, _ := os.ReadDir(dir); len(all) != 2 {
		t.Errorf("cache dir holds %d entries, want the kept icon and its source record", len(all))
	}
}
