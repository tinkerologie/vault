package handlers

import (
	"net/http"

	"github.com/tinkerologie/vault/internal/flash"
)

// GetFlash returns the Flash Drive Backup scopes and the safety exclusions
// every Flash Drive Backup applies, so the Job Editor shows the same list the
// engine enforces.
//
//	GET /api/v1/presets/flash
func (h *PresetsHandler) GetFlash(w http.ResponseWriter, _ *http.Request) {
	scopes := []map[string]string{
		{"id": flash.ScopeFull, "path": flash.Options{Scope: flash.ScopeFull}.SourcePath(flash.Root)},
		{"id": flash.ScopeConfig, "path": flash.Options{Scope: flash.ScopeConfig}.SourcePath(flash.Root)},
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"default_scope":     flash.ScopeFull,
		"scopes":            scopes,
		"logs_pattern":      flash.LogsPattern,
		"safety_exclusions": flash.SafetyRules(),
	})
}
