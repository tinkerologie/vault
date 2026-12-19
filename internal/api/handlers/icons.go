package handlers

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/safepath"
)

var vmTemplateIconRe = regexp.MustCompile(`<vmtemplate\b[^>]*\bicon=["']([^"']+)["']`)

// maxIconBytes caps one icon. Unraid caches icons larger than 512 KiB (romm's
// is 676,610 bytes), so the cap leaves room for those (#949).
const maxIconBytes = 2 << 20 // 2 MiB

// IconHandler serves locally cached Unraid container and VM raster icons.
// It only reads regular files inside fixed, known Unraid icon directories
// and Vault's own icon cache, using safepath confined roots, and never
// performs outbound network fetches: the iconcache.Fetcher fills that cache
// in the background (#949).
type IconHandler struct {
	containerIconDirs []string
	vmIconDir         string
	libvirtXMLDir     string
	// readDir lists a directory; nil means os.ReadDir. Tests count calls.
	readDir func(dir string) ([]os.DirEntry, error)
}

// NewIconHandler creates an IconHandler configured for standard Unraid
// paths. iconCacheDir is Vault's own container icon cache, searched after
// Unraid's directories; empty means none.
func NewIconHandler(iconCacheDir string) *IconHandler {
	dirs := []string{
		"/var/lib/docker/unraid/images",
		"/usr/local/emhttp/state/plugins/dynamix.docker.manager/images",
		"/boot/config/plugins/dockerMan/images",
	}
	if iconCacheDir != "" {
		dirs = append(dirs, iconCacheDir)
	}
	return &IconHandler{
		containerIconDirs: dirs,
		vmIconDir:         "/usr/local/emhttp/plugins/dynamix.vm.manager/templates/images",
		libvirtXMLDir:     "/etc/libvirt/qemu",
	}
}

// IconLocator reports whether an item has an icon the icon endpoint would
// serve. Item and discovery payloads carry its answer as has_icon so the UI
// never requests an icon that doesn't exist (#939).
type IconLocator interface {
	HasIcon(itemType, name string) bool
}

// HasIcon reports whether GetIcon would serve an icon for the item, through
// the same confined lookup GetIcon uses. It never reads an icon's bytes: it
// checks icon file metadata, lists the container icon directories when the
// exact name is missing, and reads a VM's libvirt domain XML for its icon
// name. Invalid input is no icon, and a nil handler reports no icon. To ask
// about many items, use Lookup.
func (h *IconHandler) HasIcon(itemType, name string) bool {
	return h.Lookup().HasIcon(itemType, name)
}

// Lookup returns an IconLocator for one request: it answers each (type,
// name) once and reads each container icon directory's listing at most once.
// It is not safe for concurrent use.
func (h *IconHandler) Lookup() IconLocator {
	return &iconLookup{h: h, answers: map[string]bool{}, listings: map[string]dirListing{}}
}

type dirListing struct {
	entries []os.DirEntry
	err     error
}

type iconLookup struct {
	h        *IconHandler
	answers  map[string]bool
	listings map[string]dirListing
}

func (l *iconLookup) HasIcon(itemType, name string) bool {
	if l.h == nil {
		return false
	}
	key := health.ItemKey(itemType, name)
	if has, seen := l.answers[key]; seen {
		return has
	}
	dir, fileName, ok := l.h.locate(itemType, name, l.list)
	has := ok && confinedFileFits(dir, fileName, maxIconBytes)
	l.answers[key] = has
	return has
}

// list reads a directory's listing once per lookup.
func (l *iconLookup) list(dir string) ([]os.DirEntry, error) {
	if got, seen := l.listings[dir]; seen {
		return got.entries, got.err
	}
	entries, err := l.h.listDir(dir)
	l.listings[dir] = dirListing{entries: entries, err: err}
	return entries, err
}

func (h *IconHandler) listDir(dir string) ([]os.DirEntry, error) {
	if h.readDir != nil {
		return h.readDir(dir)
	}
	return os.ReadDir(dir)
}

// requestIcons returns the locator to use for one request: an IconHandler's
// per-request Lookup, or any other locator memoised by (type, name). Nil
// stays nil.
func requestIcons(icons IconLocator) IconLocator {
	switch v := icons.(type) {
	case nil:
		return nil
	case interface{ Lookup() IconLocator }:
		return v.Lookup()
	default:
		return &memoIcons{icons: icons, answers: map[string]bool{}}
	}
}

type memoIcons struct {
	icons   IconLocator
	answers map[string]bool
}

func (m *memoIcons) HasIcon(itemType, name string) bool {
	key := health.ItemKey(itemType, name)
	has, seen := m.answers[key]
	if !seen {
		has = m.icons.HasIcon(itemType, name)
		m.answers[key] = has
	}
	return has
}

// hasIcon reports whether icons, which may be nil, has an icon for the item.
func hasIcon(icons IconLocator, itemType, name string) bool {
	return icons != nil && icons.HasIcon(itemType, name)
}

// GetIcon serves a container or VM raster icon image if present on the host.
// Invalid type or name input and a missing icon both return 404; the UI asks
// only for icons that item payloads report through has_icon.
//
//	GET /api/v1/icons/{type}/{name}
func (h *IconHandler) GetIcon(w http.ResponseWriter, r *http.Request) {
	dir, fileName, ok := h.locate(chi.URLParam(r, "type"), chi.URLParam(r, "name"), h.listDir)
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
func (h *IconHandler) locate(itemType, rawName string, list func(dir string) ([]os.DirEntry, error)) (dir, fileName string, ok bool) {
	name, err := safepath.NormalizeComponent(rawName)
	if err != nil || len(name) > 255 {
		return "", "", false
	}

	switch itemType {
	case "container":
		dir, fileName = h.findContainerIcon(name, list)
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
	case ".gif":
		return "image/gif"
	default:
		return ""
	}
}

var iconExts = []string{".png", ".webp", ".jpg", ".jpeg", ".gif"}

// openConfined opens dir with os.OpenRoot (confining all lookups to dir),
// validates fileName with safepath.NormalizeComponent and Lstats it without
// following symlinks. ok is false unless it names a regular file; the caller
// closes root when ok.
func openConfined(dir, fileName string) (root *os.Root, cleanName string, info os.FileInfo, ok bool) {
	cleanName, err := safepath.NormalizeComponent(fileName)
	if err != nil {
		return nil, "", nil, false
	}
	root, err = os.OpenRoot(dir)
	if err != nil {
		return nil, "", nil, false
	}
	info, err = root.Lstat(cleanName)
	if err != nil || !info.Mode().IsRegular() {
		_ = root.Close()
		return nil, "", nil, false
	}
	return root, cleanName, info, true
}

// readConfinedFile reads a regular, non-empty file of at most maxBytes found
// by openConfined.
func readConfinedFile(dir, fileName string, maxBytes int64) ([]byte, bool) {
	root, cleanName, _, ok := openConfined(dir, fileName)
	if !ok {
		return nil, false
	}
	defer func() { _ = root.Close() }()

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
	root, _, info, ok := openConfined(dir, fileName)
	if !ok {
		return false
	}
	_ = root.Close()
	return info.Size() > 0 && info.Size() <= maxBytes
}

func (h *IconHandler) findContainerIcon(name string, list func(dir string) ([]os.DirEntry, error)) (string, string) {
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
		entries, err := list(dir)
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
