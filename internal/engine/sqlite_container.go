package engine

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/vault/internal/dedup"
)

// containerSQLite returns the SQLite Online Backup state for a container
// item, or nil when the item does not use it.
func containerSQLite(item BackupItem, stageRoot string) *sqliteItemSnapshots {
	if !SQLiteOnlineBackupEnabled("container", item.Settings) {
		return nil
	}
	return newSQLiteItemSnapshots(item.Name, stageRoot)
}

// prepareMount runs prepareVolume for one container directory mount. The
// databases are read through resolved — the path the walk archives and the
// layer Docker bound into the container — never through a /mnt/user or
// /mnt/<pool> twin of it. A read-only mount is skipped: the container cannot
// be writing it, so its raw files are already consistent. snapshot is true
// when resolved is in a read-only Snapshot-and-Resume snapshot taken while
// the container was stopped.
func (s *sqliteItemSnapshots) prepareMount(ctx context.Context, itemName string, mnt container.MountPoint, resolved string, exclusions []string, changedSince time.Time, parent func(string) (bool, bool), snapshot bool) (context.Context, func()) {
	if s == nil {
		return ctx, func() {}
	}
	if !mnt.RW {
		log.Printf("engine: %s: mount %s is read-only; SQLite Online Backup skipped for it", itemName, mnt.Destination)
		return ctx, func() {}
	}
	return s.prepareVolume(ctx, sqliteVolume{
		Root: resolved, Label: mnt.Destination, Exclusions: exclusions,
		ChangedSince: changedSince, Parent: parent, Snapshot: snapshot,
	})
}

// finishClassicSQLite reports a container's SQLite outcome on the classic
// path. When the item also took an exec Database Dump the outcomes merge into
// one report; otherwise a captured snapshot set gets its own
// database.meta.json (kind sqlite), so a Restore Drill can tell the Restore
// Point holds verified databases.
func finishClassicSQLite(ctx context.Context, sq *sqliteItemSnapshots, result *BackupResult, destDir string) error {
	rep, ok := sq.report()
	if !ok {
		return nil
	}
	if existing, had := DatabaseDumpReportFrom(result); had {
		ReportDatabaseDump(ctx, result, mergeSQLiteReport(existing, rep))
		return nil
	}
	if rep.Captured {
		if err := WriteDatabaseDumpMeta(destDir, rep.Meta); err != nil {
			return fmt.Errorf("storing SQLite snapshot metadata for %s: %w", rep.ItemName, err)
		}
		result.Files = append(result.Files, backupFileInfo(filepath.Join(destDir, DatabaseDumpMetaFile)))
	}
	ReportDatabaseDump(ctx, result, rep)
	return nil
}

// finishChunkedSQLite is finishClassicSQLite for a dedup manifest. The merged
// report replaces the exec dump's through the context reporter, which keeps
// the last report it receives.
func finishChunkedSQLite(ctx context.Context, sq *sqliteItemSnapshots, execRep *DatabaseDumpReport, repo *dedup.Repo, m *dedup.Manifest) error {
	rep, ok := sq.report()
	if !ok {
		return nil
	}
	if execRep != nil {
		ReportDatabaseDump(ctx, nil, mergeSQLiteReport(*execRep, rep))
		return nil
	}
	if rep.Captured {
		if err := putDatabaseDumpMeta(repo, m, rep.Meta); err != nil {
			return fmt.Errorf("storing SQLite snapshot metadata for %s: %w", rep.ItemName, err)
		}
	}
	ReportDatabaseDump(ctx, nil, rep)
	return nil
}
