package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
)

func newIconRequest(itemType, name string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/icons/"+itemType+"/"+name, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("type", itemType)
	rctx.URLParams.Add("name", name)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestIconHandler_ContainerAndVM(t *testing.T) {
	tmp := t.TempDir()
	containerDir := filepath.Join(tmp, "containers")
	vmImgDir := filepath.Join(tmp, "vm-images")
	libvirtDir := filepath.Join(tmp, "libvirt")
	for _, d := range []string{containerDir, vmImgDir, libvirtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png")
	if err := os.WriteFile(filepath.Join(containerDir, "MariaDB-icon.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vmImgDir, "fedora.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	vmXML := `<domain type='kvm'><name>Fedora</name><metadata><vmtemplate xmlns="unraid" name="Fedora" icon="fedora.png" os="fedora"/></metadata></domain>`
	if err := os.WriteFile(filepath.Join(libvirtDir, "Fedora.xml"), []byte(vmXML), 0o644); err != nil {
		t.Fatal(err)
	}

	h := &IconHandler{
		containerIconDirs: []string{containerDir},
		vmIconDir:         vmImgDir,
		libvirtXMLDir:     libvirtDir,
	}

	t.Run("exact container icon", func(t *testing.T) {
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "MariaDB"))
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		if got := rr.Header().Get("Content-Type"); got != "image/png" {
			t.Fatalf("expected image/png, got %q", got)
		}
		if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("expected nosniff header, got %q", got)
		}
		if got := rr.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
			t.Fatalf("unexpected CSP header: %q", got)
		}
	})

	t.Run("case-insensitive container icon", func(t *testing.T) {
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "mariadb"))
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for case-insensitive lookup, got %d", rr.Code)
		}
	})

	t.Run("vm icon from libvirt xml", func(t *testing.T) {
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("vm", "Fedora"))
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for VM icon, got %d", rr.Code)
		}
	})

	t.Run("missing icon returns 404", func(t *testing.T) {
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "nonexistent"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("unsupported type returns 404", func(t *testing.T) {
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("folder", "MariaDB"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("path traversal rejected", func(t *testing.T) {
		for _, bad := range []string{"../etc/passwd", "..", "a/b", "a\\b", ""} {
			rr := httptest.NewRecorder()
			h.GetIcon(rr, newIconRequest("container", bad))
			if rr.Code != http.StatusNotFound {
				t.Fatalf("expected 404 for %q, got %d", bad, rr.Code)
			}
		}
	})
}
