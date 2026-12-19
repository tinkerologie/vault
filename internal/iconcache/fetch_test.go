package iconcache

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var pngIcon = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)

func serveBytes(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }
}

// allowOnly permits connections to exactly the given test servers and judges
// every other address with the real check, so a redirect to another local
// server is refused just as a private address would be in production.
func allowOnly(servers ...*httptest.Server) Option {
	allowed := map[netip.AddrPort]bool{}
	for _, srv := range servers {
		allowed[netip.MustParseAddrPort(srv.Listener.Addr().String())] = true
	}
	return withDialCheck(func(ap netip.AddrPort) error {
		if allowed[ap] {
			return nil
		}
		return checkAddr(ap)
	})
}

// trusting makes the fetcher trust the test servers' self-signed certificate.
func trusting(srv *httptest.Server) Option {
	return withRootCAs(srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs)
}

func newTLSServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// dirNames lists dir's files except the "-icon.src" source records the
// cache keeps beside each icon.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), "-icon"+sourceExt) {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestFetchCachesARasterIcon(t *testing.T) {
	srv := newTLSServer(t, serveBytes(pngIcon))
	dir := t.TempDir()
	f := New(dir, nil, allowOnly(srv), trusting(srv))

	if err := f.fetch(context.Background(), Source{Name: "sonarr", URL: srv.URL + "/sonarr-icon.png"}); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "sonarr-icon.png"))
	if err != nil || !bytes.Equal(got, pngIcon) {
		t.Fatalf("cached icon = %d bytes, %v; want the served PNG", len(got), err)
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("cache dir holds %v, want only the icon (no temp files)", names)
	}
}

// With the production dial check, the loopback test server is refused
// before any request is sent.
func TestFetchRefusesLoopbackWithTheRealCheck(t *testing.T) {
	hits := 0
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	f := New(dir, nil, trusting(srv))

	err := f.fetch(context.Background(), Source{Name: "sonarr", URL: srv.URL + "/i.png"})
	if !errors.Is(err, errBlockedAddr) {
		t.Fatalf("fetch error = %v, want errBlockedAddr", err)
	}
	if hits != 0 || len(dirNames(t, dir)) != 0 {
		t.Errorf("hits=%d files=%v; a refused address must get no request and cache nothing", hits, dirNames(t, dir))
	}
}
