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
		if got := rr.Header().Get("Cache-Control"); got != "private, max-age=3600" {
			t.Fatalf("icons sit behind auth and must not be shared-cacheable, got Cache-Control %q", got)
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

	t.Run("path traversal and symlinks rejected", func(t *testing.T) {
		for _, bad := range []string{"../etc/passwd", "..", "a/b", "a\\b", ""} {
			rr := httptest.NewRecorder()
			h.GetIcon(rr, newIconRequest("container", bad))
			if rr.Code != http.StatusNotFound {
				t.Fatalf("expected 404 for %q, got %d", bad, rr.Code)
			}
		}

		// Symlink pointing outside the icon dir must be rejected.
		outside := filepath.Join(tmp, "secret.png")
		if err := os.WriteFile(outside, pngBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(containerDir, "Sym-icon.png")); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "Sym"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for symlinked icon, got %d", rr.Code)
		}
	})

	t.Run("raster formats allowed, svg rejected, empty and oversized rejected", func(t *testing.T) {
		for _, tc := range []struct {
			file string
			name string
			want string
		}{
			{"Grafana-icon.webp", "Grafana", "image/webp"},
			{"Plex-icon.jpg", "Plex", "image/jpeg"},
		} {
			if err := os.WriteFile(filepath.Join(containerDir, tc.file), []byte("img"), 0o644); err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			h.GetIcon(rr, newIconRequest("container", tc.name))
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != tc.want {
				t.Fatalf("%s: got %d (%q), want 200 (%q)", tc.name, rr.Code, rr.Header().Get("Content-Type"), tc.want)
			}
		}

		// SVG must be rejected (prevents script execution if opened via proxy.php).
		if err := os.WriteFile(filepath.Join(containerDir, "Home-icon.svg"), []byte("<svg><script>alert(1)</script></svg>"), 0o644); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "Home"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for SVG icon, got %d", rr.Code)
		}

		// Empty icon file returns 404.
		if err := os.WriteFile(filepath.Join(containerDir, "Empty-icon.png"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		rr = httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "Empty"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for empty icon, got %d", rr.Code)
		}

		// Oversized icon (>512 KiB) returns 404.
		big := make([]byte, maxIconBytes+10)
		if err := os.WriteFile(filepath.Join(containerDir, "Big-icon.png"), big, 0o644); err != nil {
			t.Fatal(err)
		}
		rr = httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", "Big"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for oversized icon, got %d", rr.Code)
		}
	})

	t.Run("vm xml edge cases and defaults", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(libvirtDir, "NoIcon.xml"), []byte(`<domain><name>NoIcon</name></domain>`), 0o644); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("vm", "NoIcon"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for VM without icon, got %d", rr.Code)
		}

		def := NewIconHandler("")
		if len(def.containerIconDirs) == 0 || def.vmIconDir == "" || def.libvirtXMLDir == "" {
			t.Fatalf("NewIconHandler missing default paths: %+v", def)
		}
		if withCache := NewIconHandler("/var/local/vault/icons"); withCache.containerIconDirs[len(withCache.containerIconDirs)-1] != "/var/local/vault/icons" || len(withCache.containerIconDirs) != len(def.containerIconDirs)+1 {
			t.Fatalf("NewIconHandler must search the icon cache after Unraid's directories: %v", withCache.containerIconDirs)
		}

		emptyH := &IconHandler{containerIconDirs: []string{filepath.Join(tmp, "missing")}}
		rr = httptest.NewRecorder()
		emptyH.GetIcon(rr, newIconRequest("vm", "Fedora"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for empty vm dirs, got %d", rr.Code)
		}
		rr = httptest.NewRecorder()
		emptyH.GetIcon(rr, newIconRequest("container", "MariaDB"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for missing container dir, got %d", rr.Code)
		}

		// Subdirectory inside containerIconDirs is skipped during case-insensitive scan,
		// and readConfinedFile rejects bad component names, missing dirs, and directories.
		sub := filepath.Join(containerDir, "subdir-icon.png")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, ok := readConfinedFile(containerDir, "../bad", 10); ok {
			t.Fatal("expected readConfinedFile to reject traversal")
		}
		if _, ok := readConfinedFile(filepath.Join(tmp, "missing"), "a.png", 10); ok {
			t.Fatal("expected readConfinedFile to reject missing dir")
		}
		if _, ok := readConfinedFile(containerDir, "subdir-icon.png", 10); ok {
			t.Fatal("expected readConfinedFile to reject directory")
		}
		// VM with missing XML file returns 404.
		rr = httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("vm", "MissingXML"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for missing VM XML, got %d", rr.Code)
		}
		// VM pointing to missing icon image returns 404.
		if err := os.WriteFile(filepath.Join(libvirtDir, "BrokenIcon.xml"), []byte(`<domain><metadata><vmtemplate icon="doesnotexist.png"/></metadata></domain>`), 0o644); err != nil {
			t.Fatal(err)
		}
		rr = httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("vm", "BrokenIcon"))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for VM referencing missing image, got %d", rr.Code)
		}
	})
}

// HasIcon tells the UI in advance whether an icon exists, so it never asks for
// a missing one (#939). It answers exactly what GetIcon would serve.
func TestIconHandler_HasIcon(t *testing.T) {
	tmp := t.TempDir()
	containerDir := filepath.Join(tmp, "containers")
	vmImgDir := filepath.Join(tmp, "vm-images")
	libvirtDir := filepath.Join(tmp, "libvirt")
	for _, d := range []string{containerDir, vmImgDir, libvirtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	png := []byte("\x89PNG\r\n\x1a\nfake-png")
	write(filepath.Join(containerDir, "MariaDB-icon.png"), png)
	write(filepath.Join(containerDir, "Empty-icon.png"), nil)
	write(filepath.Join(containerDir, "Big-icon.png"), make([]byte, maxIconBytes+1))
	write(filepath.Join(containerDir, "Home-icon.svg"), []byte("<svg/>"))
	write(filepath.Join(tmp, "secret.png"), png)
	if err := os.Symlink(filepath.Join(tmp, "secret.png"), filepath.Join(containerDir, "Sym-icon.png")); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(vmImgDir, "fedora.png"), png)
	write(filepath.Join(libvirtDir, "Fedora.xml"), []byte(`<domain><metadata><vmtemplate icon="fedora.png"/></metadata></domain>`))
	write(filepath.Join(libvirtDir, "Broken.xml"), []byte(`<domain><metadata><vmtemplate icon="missing.png"/></metadata></domain>`))

	h := &IconHandler{containerIconDirs: []string{containerDir}, vmIconDir: vmImgDir, libvirtXMLDir: libvirtDir}

	for _, tc := range []struct {
		itemType, name string
		want           bool
	}{
		{"container", "MariaDB", true},
		{"container", "mariadb", true},
		{"vm", "Fedora", true},
		{"container", "nextcloud", false},
		{"container", "Empty", false},
		{"container", "Big", false},
		{"container", "Home", false},
		{"container", "Sym", false},
		{"vm", "Broken", false},
		{"vm", "Ghost", false},
		{"folder", "MariaDB", false},
		{"container", "../containers/MariaDB", false},
		{"container", "", false},
	} {
		if got := h.HasIcon(tc.itemType, tc.name); got != tc.want {
			t.Errorf("HasIcon(%q, %q) = %v, want %v", tc.itemType, tc.name, got, tc.want)
		}
		// HasIcon and GetIcon must agree: a reported icon is served, and an
		// item reported without one would get 404.
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest(tc.itemType, tc.name))
		if served := rr.Code == http.StatusOK; served != tc.want {
			t.Errorf("GetIcon(%q, %q) status %d disagrees with HasIcon %v", tc.itemType, tc.name, rr.Code, tc.want)
		}
	}

	if confinedFileFits(containerDir, "../secret.png", maxIconBytes) || confinedFileFits(filepath.Join(tmp, "missing"), "a.png", maxIconBytes) {
		t.Error("confinedFileFits must reject a traversal name and a missing directory")
	}

	var nilH *IconHandler
	if nilH.HasIcon("container", "MariaDB") {
		t.Error("a nil IconHandler must report no icon")
	}
}

// A lookup made for one request reads each container icon directory's
// listing at most once, however many items it is asked about (#939).
func TestIconHandler_LookupReadsEachListingOnce(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\nfake-png")
	if err := os.WriteFile(filepath.Join(dirB, "Plex-icon.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	reads := map[string]int{}
	h := &IconHandler{containerIconDirs: []string{dirA, dirB}}
	h.readDir = func(dir string) ([]os.DirEntry, error) {
		reads[dir]++
		return os.ReadDir(dir)
	}
	lookup := h.Lookup()
	for _, name := range []string{"plex", "sonarr", "radarr", "plex"} {
		if got, want := lookup.HasIcon("container", name), name == "plex"; got != want {
			t.Errorf("HasIcon(container, %q) = %v, want %v", name, got, want)
		}
	}
	if reads[dirA] != 1 || reads[dirB] != 1 {
		t.Errorf("listings read %v, want each directory once", reads)
	}
	var nilH *IconHandler
	if nilH.Lookup().HasIcon("container", "plex") {
		t.Error("a nil IconHandler's lookup must report no icon")
	}
}

// Unraid serves cached container icons up to at least romm's 676,610 bytes,
// so Vault accepts icons up to 2 MiB and refuses one byte more (#949).
func TestIconHandler_TwoMiBCap(t *testing.T) {
	dir := t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\n")
	sized := func(n int) []byte { return append(append([]byte{}, png...), make([]byte, n-len(png))...) }
	for name, size := range map[string]int{"romm": 676610, "edge": 2 << 20, "over": 2<<20 + 1} {
		if err := os.WriteFile(filepath.Join(dir, name+"-icon.png"), sized(size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := &IconHandler{containerIconDirs: []string{dir}}
	for _, tc := range []struct {
		name string
		want bool
	}{{"romm", true}, {"edge", true}, {"over", false}} {
		if got := h.HasIcon("container", tc.name); got != tc.want {
			t.Errorf("HasIcon(container, %q) = %v, want %v", tc.name, got, tc.want)
		}
		rr := httptest.NewRecorder()
		h.GetIcon(rr, newIconRequest("container", tc.name))
		if served := rr.Code == http.StatusOK; served != tc.want {
			t.Errorf("GetIcon(container, %q) status %d, want served=%v", tc.name, rr.Code, tc.want)
		}
		if tc.want && rr.Body.Len() == 0 {
			t.Errorf("GetIcon(container, %q) served an empty body", tc.name)
		}
	}
}

// VM icons come from the icon attribute of Unraid's <vmtemplate> libvirt
// metadata, as Unraid writes it: namespaced, either quote style, any
// attribute order, and a domain name with spaces (#949).
func TestIconHandler_VMIconFromLibvirtMetadata(t *testing.T) {
	tmp := t.TempDir()
	vmImgDir, libvirtDir := filepath.Join(tmp, "images"), filepath.Join(tmp, "qemu")
	for _, d := range []string{vmImgDir, libvirtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	png := []byte("\x89PNG\r\n\x1a\nfake-png")
	for _, f := range []string{"windows11.png", "ubuntu.png"} {
		if err := os.WriteFile(filepath.Join(vmImgDir, f), png, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	domains := map[string]string{
		"Windows 11": `<domain type='kvm' id='1'>
  <name>Windows 11</name>
  <metadata>
    <vmtemplate xmlns="unraid" name="Windows 11" iconold="windows.png" icon="windows11.png" os="windows11" webui="" storage="default"/>
  </metadata>
</domain>`,
		"Ubuntu": `<domain type='kvm'><name>Ubuntu</name><metadata><vmtemplate xmlns='unraid' name='Ubuntu' icon='ubuntu.png' os='ubuntu'/></metadata></domain>`,
		// Only the file name is used, inside the template images directory.
		"Pathed": `<domain><metadata><vmtemplate xmlns="unraid" icon="../../../etc/ubuntu.png"/></metadata></domain>`,
	}
	for name, xml := range domains {
		if err := os.WriteFile(filepath.Join(libvirtDir, name+".xml"), []byte(xml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := &IconHandler{vmIconDir: vmImgDir, libvirtXMLDir: libvirtDir}
	for name, want := range map[string]bool{"Windows 11": true, "Ubuntu": true, "Pathed": true, "Missing": false} {
		if got := h.HasIcon("vm", name); got != want {
			t.Errorf("HasIcon(vm, %q) = %v, want %v", name, got, want)
		}
	}
}
