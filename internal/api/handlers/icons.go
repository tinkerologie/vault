package handlers

import (
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
)

const maxIconBytes = 512 * 1024 // 512 KiB cap per icon

// IconHandler serves locally cached Unraid container and VM icons.
// It only reads from fixed, known Unraid icon directories and never performs
// outbound network fetches.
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

// GetIcon serves a container or VM icon image if present on the host.
//
//	GET /api/v1/icons/{type}/{name}
func (h *IconHandler) GetIcon(w http.ResponseWriter, r *http.Request) {
	itemType := chi.URLParam(r, "type")
	name := chi.URLParam(r, "name")

	if !isSafeIconKey(name) {
		http.NotFound(w, r)
		return
	}

	var iconPath string
	switch itemType {
	case "container":
		iconPath = h.findContainerIcon(name)
	case "vm":
		iconPath = h.findVMIcon(name)
	default:
		http.NotFound(w, r)
		return
	}

	if iconPath == "" {
		http.NotFound(w, r)
		return
	}

	contentType := iconContentType(iconPath)
	if contentType == "" {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(iconPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxIconBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxIconBytes {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func isSafeIconKey(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\:`+"\x00") || strings.Contains(name, "..") {
		return false
	}
	return true
}

func iconContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".svg":
		return "image/svg+xml"
	default:
		return ""
	}
}

var iconExts = []string{".png", ".webp", ".jpg", ".jpeg", ".svg"}

func (h *IconHandler) findContainerIcon(name string) string {
	// Unraid names cached container icons "<ContainerName>-icon.<ext>".
	lowerTarget := strings.ToLower(name) + "-icon."
	for _, dir := range h.containerIconDirs {
		// Fast path: exact case match.
		for _, ext := range iconExts {
			candidate := filepath.Join(dir, name+"-icon"+ext)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
		// Fallback: case-insensitive match within the directory.
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			fname := entry.Name()
			if strings.HasPrefix(strings.ToLower(fname), lowerTarget) && iconContentType(fname) != "" {
				return filepath.Join(dir, fname)
			}
		}
	}
	return ""
}

func (h *IconHandler) findVMIcon(name string) string {
	if h.vmIconDir == "" {
		return ""
	}
	// First check libvirt domain XML for Unraid's <vmtemplate icon="..."/> metadata.
	if iconFile := h.vmIconFromXML(name); iconFile != "" {
		base := filepath.Base(iconFile)
		if isSafeIconKey(base) && iconContentType(base) != "" {
			candidate := filepath.Join(h.vmIconDir, base)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func (h *IconHandler) vmIconFromXML(name string) string {
	if h.libvirtXMLDir == "" {
		return ""
	}
	xmlPath := filepath.Join(h.libvirtXMLDir, name+".xml")
	f, err := os.Open(xmlPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	dec := xml.NewDecoder(io.LimitReader(f, 256*1024))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "vmtemplate" {
			continue
		}
		for _, attr := range start.Attr {
			if attr.Name.Local == "icon" && attr.Value != "" {
				return attr.Value
			}
		}
	}
}
