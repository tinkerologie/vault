package runner

import (
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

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

// setSQLiteReference gives a differential or incremental container/folder
// item the time its parent run started (#791). SQLite Online Backup treats a
// database as unchanged only when neither its file nor its -wal was written
// after that time: the parent Restore Point's own timestamp is taken when
// the run finishes, after its snapshots, so a commit made while that run was
// still going would otherwise be skipped. When the parent run cannot be
// read, no reference is set and every database is snapshotted.
func (r *Runner) setSQLiteReference(settings map[string]any, itemType string, parent *db.RestorePoint) {
	if (itemType != "container" && itemType != "folder") || parent == nil || parent.JobRunID == 0 {
		return
	}
	run, err := r.db.GetJobRun(parent.JobRunID)
	if err != nil || run.StartedAt.IsZero() {
		return
	}
	settings[engine.SettingSQLiteChangedSince] = run.StartedAt.UTC().Format(time.RFC3339)
}
