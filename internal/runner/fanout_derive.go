package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// A PBS Destination stores complete trees, so a run with one captures every item
// in full (ADR 0023). The Classic Destinations of that run keep their Backup
// Chains: each gets, from that capture, what changed since its own parent.

// keepChains marks the Classic targets that need that, with where to stage it.
func keepChains(healthy []*fanoutTarget, stageDest db.StorageDestination) {
	if !slices.ContainsFunc(healthy, func(t *fanoutTarget) bool { return !t.dest.Supports(destsupport.IncrementalBackups) }) {
		return // the capture itself is incremental when it can be
	}
	for _, t := range healthy {
		if !t.dest.DedupEnabled && t.bt.BackupType != "full" && t.bt.ParentRP != nil {
			t.chainStage = &stageDest
		}
	}
}

// reduceToChanges returns the item as the next step of target t's Backup Chain,
// and a function that frees its staging space. It returns the full capture when
// t's parent has nothing to compare it with, or when the comparison fails: a
// full item is a valid step of any chain.
func (r *Runner) reduceToChanges(ctx context.Context, runID int64, c capturedItemEntry, t *fanoutTarget, passphrase string) (capturedItemEntry, func()) {
	keep := func() {}
	if t.chainStage == nil || !c.fullCapture || !classicDiffListingType(c.dbItem.ItemType) {
		return c, keep
	}
	if _, needFull := selectFanoutEarliestParent([]*fanoutTarget{t}, c.dbItem); needFull {
		return c, keep
	}
	if saved, _ := c.dbItem.ParsedSettings(); flash.IsItem(c.dbItem.ItemType, saved) && flashScopeChanged(t.bt.ParentRP, c.dbItem, flash.OptionsFrom(saved)) {
		return c, keep
	}
	item := c.engineItem
	item.Settings = maps.Clone(item.Settings)
	r.setParentBaseline(item, t, passphrase)
	details := map[string]any{"item_name": c.dbItem.ItemName, "destination": t.dest.Name, "parent_restore_point_id": t.bt.ParentRP.ID}
	if since, _ := item.Settings["changed_since"].(string); since == "" {
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Storing %s in full on %q: the last Restore Point there has no list of files to compare with", c.dbItem.ItemName, t.dest.Name), details)
		return c, keep
	}

	override, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	dir, cleanup, err := tempdir.CreateBackupDir(tempdir.StorageConfig{
		Type: t.chainStage.Type, Config: t.chainStage.Config, StageBeside: t.chainStage.StageBesideDestination,
	}, override)
	if err == nil {
		var result *engine.BackupResult
		result, err = engine.DeriveIncremental(ctx, item, c.result, c.tmpDir, dir, func() {
			r.lastProgressMu.Lock()
			r.lastProgress = time.Now()
			r.lastProgressMu.Unlock()
		})
		if err == nil {
			r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Storing what changed in %s since Restore Point #%d on %q: %s of %s",
				c.dbItem.ItemName, t.bt.ParentRP.ID, t.dest.Name, format.Bytes(float64(stagedFiles{dir: dir}.size())), format.Bytes(float64(stagedFiles{dir: c.tmpDir}.size()))), details)
			c.engineItem, c.result, c.tmpDir, c.fullCapture = item, result, dir, false
			return c, cleanup
		}
		cleanup()
	}
	if ctx.Err() == nil {
		details["error"] = err.Error()
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Storing %s in full on %q: the changes could not be separated: %v", c.dbItem.ItemName, t.dest.Name, err), details)
	}
	return c, keep
}

// setParentBaseline gives item the settings of an incremental capture against
// t's parent. changed_since stays away when the parent has no list of files.
func (r *Runner) setParentBaseline(item engine.BackupItem, t *fanoutTarget, passphrase string) {
	parent := t.bt.ParentRP
	// The Restore Point was recorded at the end of its run. What changed while
	// that run was going on may not be in it.
	since := parent.CreatedAt
	if run, err := r.db.GetJobRun(parent.JobRunID); err == nil && !run.StartedAt.IsZero() && run.StartedAt.Before(since) {
		since = run.StartedAt
	}
	item.Settings["changed_since"] = since.UTC().Format(time.RFC3339)
	if item.Type == "container" {
		if digest := parent.ItemImageDigests()[item.Name]; digest != "" {
			item.Settings[engine.SettingPrevImageDigest] = digest
		}
		paths, resolved := r.loadParentVolumeListingPaths(parent, t.dest, item.Name, passphrase)
		applyClassicDiffListing(item.Settings, item.Type, nil, paths, resolved)
		return
	}
	applyClassicDiffListing(item.Settings, item.Type, r.loadParentListingPaths(parent, t.dest, item.Name, passphrase), nil, nil)
}
