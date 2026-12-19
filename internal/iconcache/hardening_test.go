package iconcache

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func fetchInto(t *testing.T, dir string, src Source, opts ...Option) error {
	t.Helper()
	return New(dir, nil, opts...).fetch(context.Background(), src)
}

func TestFetchRefusesNonHTTPSAndCredentialURLs(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(pngIcon)
	}))
	t.Cleanup(plain.Close)
	tlsSrv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(pngIcon)
	}))
	opts := []Option{withDialCheck(func(netip.AddrPort) error { return nil }), trusting(tlsSrv)}
	withUser := strings.Replace(tlsSrv.URL, "https://", "https://user:pass@", 1)
	for _, raw := range []string{plain.URL + "/i.png", withUser + "/i.png", "ftp://example.com/i.png", "https:///i.png", "://bad"} {
		dir := t.TempDir()
		if err := fetchInto(t, dir, Source{Name: "app", URL: raw}, opts...); err == nil {
			t.Errorf("fetch(%q) succeeded, want refusal", raw)
		}
		if names := dirNames(t, dir); len(names) != 0 {
			t.Errorf("fetch(%q) cached %v", raw, names)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("refused URLs got %d requests, want none", hits.Load())
	}
}

// A redirect is a new connection, and the address check runs again for it.
func TestFetchRefusesARedirectToAPrivateAddress(t *testing.T) {
	var privateHits atomic.Int32
	private := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateHits.Add(1)
		_, _ = w.Write(pngIcon)
	}))
	public := newTLSServer(t, http.RedirectHandler(private.URL+"/admin.png", http.StatusFound))
	dir := t.TempDir()

	err := fetchInto(t, dir, Source{Name: "app", URL: public.URL + "/i.png"}, allowOnly(public), trusting(public))
	if err == nil || !strings.Contains(err.Error(), errBlockedAddr.Error()) {
		t.Fatalf("fetch error = %v, want the redirect target refused", err)
	}
	if privateHits.Load() != 0 || len(dirNames(t, dir)) != 0 {
		t.Errorf("private server got %d requests and cache holds %v; want neither", privateHits.Load(), dirNames(t, dir))
	}
}

func TestFetchRefusesARedirectToPlainHTTP(t *testing.T) {
	srv := newTLSServer(t, http.RedirectHandler("http://example.com/i.png", http.StatusFound))
	if err := fetchInto(t, t.TempDir(), Source{Name: "app", URL: srv.URL}, allowOnly(srv), trusting(srv)); err == nil {
		t.Fatal("a redirect to http:// was followed")
	}
}

// At most three redirects are followed.
func TestFetchFollowsAtMostThreeRedirects(t *testing.T) {
	var srv *httptest.Server
	srv = newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
		if n > 0 {
			http.Redirect(w, r, fmt.Sprintf("%s/hop/%d", srv.URL, n-1), http.StatusFound)
			return
		}
		_, _ = w.Write(pngIcon)
	}))
	opts := []Option{allowOnly(srv), trusting(srv)}
	if err := fetchInto(t, t.TempDir(), Source{Name: "app", URL: srv.URL + "/hop/3"}, opts...); err != nil {
		t.Errorf("three redirects: %v, want success", err)
	}
	if err := fetchInto(t, t.TempDir(), Source{Name: "app", URL: srv.URL + "/hop/4"}, opts...); err == nil {
		t.Error("four redirects were followed, want refusal")
	}
}

func TestFetchEnforcesTheTwoMiBCap(t *testing.T) {
	sized := func(n int) []byte { return append(append([]byte{}, pngIcon[:8]...), make([]byte, n-8)...) }
	for _, tc := range []struct {
		size int
		ok   bool
	}{{2 << 20, true}, {2<<20 + 1, false}, {8 << 20, false}} {
		srv := newTLSServer(t, serveBytes(sized(tc.size)))
		dir := t.TempDir()
		err := fetchInto(t, dir, Source{Name: "app", URL: srv.URL}, allowOnly(srv), trusting(srv))
		if (err == nil) != tc.ok {
			t.Errorf("size %d: err = %v, want ok=%v", tc.size, err, tc.ok)
		}
		if !tc.ok && len(dirNames(t, dir)) != 0 {
			t.Errorf("size %d: oversized icon cached: %v", tc.size, dirNames(t, dir))
		}
	}
}

// Only PNG, JPEG, GIF and WebP are cached, judged by the bytes themselves,
// never by the URL or Content-Type header.
func TestFetchAcceptsOnlyRasterContent(t *testing.T) {
	for _, tc := range []struct {
		label, header string
		body          []byte
		wantFile      string
	}{
		{"png", "image/png", pngIcon, "app-icon.png"},
		{"jpeg", "image/jpeg", []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00rest"), "app-icon.jpg"},
		{"gif", "image/gif", []byte("GIF89a\x01\x00\x01\x00rest"), "app-icon.gif"},
		{"webp", "image/webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 rest"), "app-icon.webp"},
		{"svg", "image/png", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), ""},
		{"html", "image/png", []byte("<!DOCTYPE html><html><script>alert(1)</script></html>"), ""},
		{"text", "image/png", []byte("not an image"), ""},
		{"empty", "image/png", nil, ""},
	} {
		srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", tc.header)
			_, _ = w.Write(tc.body)
		}))
		dir := t.TempDir()
		err := fetchInto(t, dir, Source{Name: "app", URL: srv.URL + "/icon.png"}, allowOnly(srv), trusting(srv))
		names := dirNames(t, dir)
		if tc.wantFile == "" {
			if err == nil || len(names) != 0 {
				t.Errorf("%s: err=%v cached=%v, want refusal and nothing cached", tc.label, err, names)
			}
			continue
		}
		if err != nil || len(names) != 1 || names[0] != tc.wantFile {
			t.Errorf("%s: err=%v cached=%v, want %s", tc.label, err, names, tc.wantFile)
			continue
		}
		if got, _ := os.ReadFile(filepath.Join(dir, tc.wantFile)); !bytes.Equal(got, tc.body) {
			t.Errorf("%s: cached bytes differ from served bytes", tc.label)
		}
	}
}

func TestFetchRefusesNonOKStatus(t *testing.T) {
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(pngIcon)
	}))
	dir := t.TempDir()
	if err := fetchInto(t, dir, Source{Name: "app", URL: srv.URL}, allowOnly(srv), trusting(srv)); err == nil || len(dirNames(t, dir)) != 0 {
		t.Fatalf("a 404 body was cached (err=%v)", err)
	}
}

// The fetcher keeps no cookie jar and sends no credentials, so a cookie set
// on one hop is not replayed on the next.
func TestFetchSendsNoCookiesOrCredentials(t *testing.T) {
	var seen []http.Header
	var srv *httptest.Server
	srv = newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		if r.URL.Path == "/start" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "s3cret", Path: "/"})
			http.Redirect(w, r, srv.URL+"/icon.png", http.StatusFound)
			return
		}
		_, _ = w.Write(pngIcon)
	}))
	if err := fetchInto(t, t.TempDir(), Source{Name: "app", URL: srv.URL + "/start"}, allowOnly(srv), trusting(srv)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	for i, h := range seen {
		if h.Get("Cookie") != "" || h.Get("Authorization") != "" {
			t.Errorf("request %d sent Cookie=%q Authorization=%q", i, h.Get("Cookie"), h.Get("Authorization"))
		}
	}
}

func TestFetchRefusesAnInvalidContainerName(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	for _, name := range []string{"", "..", "a/b"} {
		if err := fetchInto(t, t.TempDir(), Source{Name: name, URL: srv.URL}, allowOnly(srv), trusting(srv)); err == nil {
			t.Errorf("fetch for container %q succeeded", name)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("invalid names caused %d requests", hits.Load())
	}
}

func TestFetchRefusesATruncatedBody(t *testing.T) {
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write(pngIcon[:16])
	}))
	dir := t.TempDir()
	if err := fetchInto(t, dir, Source{Name: "app", URL: srv.URL}, allowOnly(srv), trusting(srv)); err == nil || len(dirNames(t, dir)) != 0 {
		t.Fatalf("a truncated icon was cached (err=%v)", err)
	}
}

// A failed write leaves neither the icon nor a temporary file behind.
func TestFetchReportsCacheWriteFailures(t *testing.T) {
	srv := newTLSServer(t, serveBytes(pngIcon))
	opts := []Option{allowOnly(srv), trusting(srv)}
	if err := fetchInto(t, filepath.Join(t.TempDir(), "missing"), Source{Name: "app", URL: srv.URL}, opts...); err == nil {
		t.Error("fetch into a missing cache directory succeeded")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "app-icon.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := fetchInto(t, dir, Source{Name: "app", URL: srv.URL}, opts...); err == nil {
		t.Error("fetch over a directory in the cache succeeded")
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("cache holds %v after a failed publish, want only the blocking directory", names)
	}
	if os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
		if err := fetchInto(t, ro, Source{Name: "app", URL: srv.URL}, opts...); err == nil {
			t.Error("fetch into a read-only cache succeeded")
		}
	}
}

func TestDialControlRefusesAnUnparseableAddress(t *testing.T) {
	if err := dialControl(func(netip.AddrPort) error { return nil })("tcp", "example.com:443", nil); err == nil {
		t.Error("dialControl accepted an unresolved address")
	}
}
