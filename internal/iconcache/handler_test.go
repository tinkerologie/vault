package iconcache_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/iconcache"
)

// A container with no local icon reports has_icon false until the
// background fetch caches its remote icon; then has_icon is true and the
// icon endpoint serves it (#949).
func TestHasIconFlipsOnceTheRemoteIconIsCached(t *testing.T) {
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(gif) }))
	t.Cleanup(srv.Close)

	cacheDir := t.TempDir()
	icons := handlers.NewIconHandler(cacheDir)
	fetcher := iconcache.New(cacheDir,
		func(context.Context) ([]iconcache.Source, error) {
			return []iconcache.Source{{Name: "telegraf", URL: srv.URL + "/telegraf.gif"}}, nil
		},
		iconcache.WithSkip(func(name string) bool { return icons.HasIcon("container", name) }),
		iconcache.WithDialCheck(func(netip.AddrPort) error { return nil }),
		iconcache.WithRootCAs(srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs),
	)

	if icons.HasIcon("container", "telegraf") {
		t.Fatal("has_icon is true before the fetch")
	}
	fetcher.Sync(context.Background())
	if !icons.HasIcon("container", "telegraf") {
		t.Fatal("has_icon is still false after the fetch cached the icon")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/icons/container/telegraf", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("type", "container")
	rctx.URLParams.Add("name", "telegraf")
	rr := httptest.NewRecorder()
	icons.GetIcon(rr, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/gif" || rr.Body.String() != string(gif) {
		t.Fatalf("GetIcon = %d %q (%d bytes), want the cached GIF", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
	}
}
