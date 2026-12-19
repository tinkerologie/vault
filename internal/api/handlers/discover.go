package handlers

import (
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
)

// DiscoverHandler exposes container and VM discovery via the engine.
type DiscoverHandler struct {
	// db is used only to read the label_exclusions_enabled setting, so mount
	// discovery reports the same exclusions the backup will apply. Nil is
	// tolerated (tests construct the handler bare) and falls back to the
	// catalog default.
	db *db.DB
	// icons answers has_icon for container and VM items (#939). Nil reports
	// no icon for every item.
	icons IconLocator
}

// NewDiscoverHandler creates a new DiscoverHandler.
func NewDiscoverHandler(database *db.DB) *DiscoverHandler {
	return &DiscoverHandler{db: database}
}

// SetIconLocator sets how discovered containers and VMs report has_icon.
func (h *DiscoverHandler) SetIconLocator(icons IconLocator) {
	h.icons = icons
}

// discoveredItem is a discovered container or VM plus whether it has an icon,
// so the UI never requests one that doesn't exist (#939).
type discoveredItem struct {
	engine.BackupItem
	HasIcon bool `json:"has_icon"`
}

// withIconFlags adds has_icon to each item. icons may be nil.
func withIconFlags(items []engine.BackupItem, icons IconLocator) []discoveredItem {
	icons = requestIcons(icons)
	out := make([]discoveredItem, len(items))
	for i, item := range items {
		out[i] = discoveredItem{BackupItem: item, HasIcon: hasIcon(icons, item.Type, item.Name)}
	}
	return out
}

// labelExclusionsEnabled reports the setting, defaulting to the catalog value
// when unavailable — discovery is advisory, so it degrades rather than fails.
func (h *DiscoverHandler) labelExclusionsEnabled() bool {
	if h.db == nil {
		return docsmeta.DefaultBool("label_exclusions_enabled")
	}
	on, err := h.db.GetSettingBool("label_exclusions_enabled", docsmeta.DefaultBool("label_exclusions_enabled"))
	if err != nil {
		log.Printf("discover: reading label_exclusions_enabled: %v", err)
		return docsmeta.DefaultBool("label_exclusions_enabled")
	}
	return on
}

// appdataPath reports the configured appdata_path setting, defaulting to the
// catalog value when unavailable.
func (h *DiscoverHandler) appdataPath() string {
	if h.db == nil {
		return docsmeta.DefaultFor("appdata_path")
	}
	p, err := h.db.GetSetting("appdata_path", docsmeta.DefaultFor("appdata_path"))
	if err != nil || p == "" {
		if err != nil {
			log.Printf("discover: reading appdata_path: %v", err)
		}
		return docsmeta.DefaultFor("appdata_path")
	}
	return p
}

// ListContainers returns all Docker containers discoverable by the engine.
//
//	GET /api/v1/containers
func (h *DiscoverHandler) ListContainers(w http.ResponseWriter, r *http.Request) {
	handler, err := engine.NewContainerHandler()
	if err != nil {
		// Docker not available — return empty list, not an error.
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	items, err := handler.ListItems()
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"items":     withIconFlags(items, h.icons),
		"available": true,
	})
}

// ContainerMounts returns the bind mounts of a single container, each annotated
// with the auto-skip verdict from the backup engine so the job wizard can render
// per-mount include/exclude toggles.
//
//	GET /api/v1/containers/{name}/mounts
func (h *DiscoverHandler) ContainerMounts(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")

	handler, err := engine.NewContainerHandler()
	if err != nil {
		// Docker not available — return empty list, not an error.
		respondJSON(w, http.StatusOK, map[string]any{
			"mounts":    []engine.MountInfo{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	mounts, err := handler.ListMounts(r.Context(), name, h.labelExclusionsEnabled(), h.appdataPath())
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"mounts":    []engine.MountInfo{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"mounts":    mounts,
		"available": true,
	})
}

// ListVMs returns all libvirt VMs discoverable by the engine.
//
//	GET /api/v1/vms
func (h *DiscoverHandler) ListVMs(w http.ResponseWriter, r *http.Request) {
	handler, err := engine.NewVMHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                       //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		// libvirt not available — return empty list gracefully.
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	items, err := handler.ListItems() //nolint:staticcheck // platform-dependent
	if err != nil {                   //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"items":     withIconFlags(items, h.icons),
		"available": true,
	})
}

// ListFolders returns folder presets (e.g. Flash Drive) discoverable by the engine.
//
//	GET /api/v1/folders
func (h *DiscoverHandler) ListFolders(w http.ResponseWriter, r *http.Request) {
	handler, err := engine.NewFolderHandler()
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	items, err := handler.ListItems()
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"available": true,
	})
}

// ListPlugins returns installed Unraid plugins discoverable by the engine.
//
//	GET /api/v1/plugins
func (h *DiscoverHandler) ListPlugins(w http.ResponseWriter, r *http.Request) {
	handler, err := engine.NewPluginHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                           //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		// Plugin handler not available (non-Linux) — return empty list gracefully.
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	items, err := handler.ListItems() //nolint:staticcheck // platform-dependent
	if err != nil {                   //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"available": true,
	})
}

// ListZFSDatasets returns all ZFS datasets discoverable by the engine.
//
//	GET /api/v1/zfs
func (h *DiscoverHandler) ListZFSDatasets(w http.ResponseWriter, r *http.Request) {
	handler, err := engine.NewZFSHandler() //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
	if err != nil {                        //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		// ZFS not available — return empty list gracefully.
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	items, err := handler.ListItems() //nolint:staticcheck // platform-dependent
	if err != nil {                   //nolint:staticcheck // platform-dependent: stub always returns error on non-Linux
		respondJSON(w, http.StatusOK, map[string]any{
			"items":     []engine.BackupItem{},
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"available": true,
	})
}
