package runner

import "github.com/tinkerologie/vault/internal/engine"

// forwardSQLiteSetting passes the item's effective SQLite Online Backup
// choice (#791) to the engine as an explicit setting. It is resolved from the
// item's own settings: in stop_all mode the runner also marks every container
// no_stop for the engine, but only a Keep running container is backed up
// live and gets SQLite Online Backup by default.
func forwardSQLiteSetting(engineSettings map[string]any, itemType string, itemSettings map[string]any) {
	if itemType != "container" && itemType != "folder" {
		return
	}
	engineSettings[engine.SettingSQLiteOnlineBackup] = engine.SQLiteOnlineBackupEnabled(itemType, itemSettings)
}
