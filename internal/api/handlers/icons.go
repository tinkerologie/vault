package handlers

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/safepath"
)

var vmTemplateIconRe = regexp.MustCompile(`<vmtemplate\b[^>]*\bicon=["']([^"']+)["']`)

const maxIconBytes = 512 * 1024 // 512 KiB cap per icon

// IconHandler serves locally cached Unraid container and VM raster icons.
// It only reads regular files inside fixed, known Unraid icon directories
// using safepath confined roots and never performs outbound network fetches.
type IconHandler struct {
	containerIconDirs []string
	vmIconDir         string
	libvirtXMLDir     string
}

// NewIconHandler creates an IconHandler configured for standard Unraid paths.
func NewIconHandler() *IconHandler {
	return &IconHandler{
		containerIconDirs: []string{
			"/var/lib/docker/unraid/images",
			"/usr/local/emhttp/state/plugins/dynamix.docker.manager/images",
			"/boot/config/plugins/dockerMan/images",
		},
		vmIconDir:     "/usr/local/emhttp/plugins/dynamix.vm.manager/templates/images",
		libvirtXMLDir: "/etc/libvirt/qemu",
	}
}

// IconLocator reports whether an item has an icon the icon endpoint would
// serve. Item and discovery payloads carry its answer as has_icon so the UI
// never requests an icon that doesn't exist (#939).
type IconLocator interface {
	HasIcon(itemType, name string) bool
}

// HasIcon reports whether GetIcon would serve an icon for the item. It reads
// file metadata only, through the same confined lookup GetIcon uses, and
// treats invalid input as no icon. A nil handler reports no icon.
func (h *IconHandler) HasIcon(itemType, name string) bool {
	if h == nil {
		return false
	}
	dir, fileName, ok := h.locate(itemType, name)
	return ok && confinedFileFits(dir, fileName, maxIconBytes)
}

// GetIcon serves a container or VM raster icon image if present on the host.
// Invalid type or name input and a missing icon both return 404; the UI asks
// only for icons that item payloads report through has_icon.
//
//	GET /api/v1/icons/{type}/{name}
func (h *IconHandler) GetIcon(w http.ResponseWriter, r *http.Request) {
	dir, fileName, ok := h.locate(chi.URLParam(r, "type"), chi.URLParam(r, "name"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	data, ok := readConfinedFile(dir, fileName, maxIconBytes)
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", iconContentType(fileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- binary raster image bytes read from confined Unraid icon dir with nosniff + sandbox CSP
	_, _ = w.Write(data)
}

// locate validates the item type and name and finds the raster icon file for
// it inside the fixed icon directories. ok is false for invalid input, an
// unsupported type, or no raster icon.
func (h *IconHandler) locate(itemType, rawName string) (dir, fileName string, ok bool) {
	name, err := safepath.NormalizeComponent(rawName)
	if err != nil || len(name) > 255 {
		return "", "", false
	}

	switch itemType {
	case "container":
		dir, fileName = h.findContainerIcon(name)
	case "vm":
		dir, fileName = h.findVMIcon(name)
	default:
		return "", "", false
	}

	if dir == "" || fileName == "" || iconContentType(fileName) == "" {
		return "", "", false
	}
	return dir, fileName, true
}

// iconContentType allows strictly raster image formats (never SVG) so a cached
// icon can never execute embedded script if opened directly via proxy.php.
func iconContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return ""
	}
}

var iconExts = []string{".png", ".webp", ".jpg", ".jpeg"}

// readConfinedFile opens dir with os.OpenRoot (confining all lookups to dir),
// validates fileName with safepath.NormalizeComponent, rejects symlinks and
// non-regular files, and reads up to maxBytes.
func readConfinedFile(dir, fileName string, maxBytes int64) ([]byte, bool) {
	cleanName, err := safepath.NormalizeComponent(fileName)
	if err != nil {
		return nil, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(cleanName)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}

	f, err := root.Open(cleanName)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

// confinedFileFits reports whether readConfinedFile would accept the file: a
// regular, non-empty file no larger than maxBytes, found without following
// symlinks. It reads metadata only.
func confinedFileFits(dir, fileName string, maxBytes int64) bool {
	cleanName, err := safepath.NormalizeComponent(fileName)
	if err != nil {
		return false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(cleanName)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxBytes
}

func (h *IconHandler) findContainerIcon(name string) (string, string) {
	// Unraid names cached container icons "<ContainerName>-icon.<ext>".
	lowerTarget := strings.ToLower(name) + "-icon."
	for _, dir := range h.containerIconDirs {
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		// Fast path: exact case match (regular file only, no symlinks).
		for _, ext := range iconExts {
			candidate := name + "-icon" + ext
			if info, statErr := root.Lstat(candidate); statErr == nil && info.Mode().IsRegular() {
				_ = root.Close()
				return dir, candidate
			}
		}
		_ = root.Close()

		// Fallback: case-insensitive match within the directory.
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			fname := entry.Name()
			if strings.HasPrefix(strings.ToLower(fname), lowerTarget) && iconContentType(fname) != "" {
				return dir, fname
			}
		}
	}
	return "", ""
}

func (h *IconHandler) findVMIcon(name string) (string, string) {
	if h.vmIconDir == "" {
		return "", ""
	}
	// Check libvirt domain XML for Unraid's <vmtemplate icon="..."/> metadata.
	if iconFile := h.vmIconFromXML(name); iconFile != "" {
		cleanBase, err := safepath.NormalizeComponent(filepath.Base(iconFile))
		if err == nil && iconContentType(cleanBase) != "" {
			return h.vmIconDir, cleanBase
		}
	}
	return "", ""
}

func (h *IconHandler) vmIconFromXML(name string) string {
	if h.libvirtXMLDir == "" {
		return ""
	}
	data, ok := readConfinedFile(h.libvirtXMLDir, name+".xml", 256*1024)
	if !ok {
		return ""
	}
	m := vmTemplateIconRe.FindSubmatch(data)
	if len(m) < 2 {
		return ""
	}
	return string(m[1])
}
