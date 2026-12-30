package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/tempdir"
)

type FolderRestoreWork struct {
	Target engine.ReviewedFolderTarget
	// Flash marks a Flash Drive Backup: Target is FlashRoot in boot-drive
	// layout, never on the live boot drive, and the restored
	// config/disk.cfg gets startArray="no".
	Flash     bool
	FlashRoot string
}

func (FolderRestoreWork) RequiresPassphrase() bool { return false }

func (work FolderRestoreWork) restore(ctx context.Context, r *Runner, approved *ApprovedRestore, passphrase string, reporter restoreProgressReporter) error {
	plan := approved.Plan
	if err := r.checkApprovedFlashTarget(plan, work); err != nil {
		return err
	}
	var flashRoot *os.Root
	if work.Flash {
		pinned, err := flash.PinRestoreRoot(work.FlashRoot)
		if err != nil {
			return err
		}
		flashRoot = pinned
		defer flashRoot.Close()
	}
	stageOverride, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	stage, cleanup, err := tempdir.CreateRestoreDirOutside(stageOverride, work.Target.Resolved)
	if err != nil {
		return err
	}
	defer cleanup()

	folder, err := engine.NewFolderHandler()
	if err != nil {
		return err
	}
	item := engine.BackupItem{
		Name: plan.Item.ItemName, Type: "folder",
		Settings: map[string]any{"path": work.Target.Configured, engine.SettingCleanDestination: work.Target.Clean},
	}
	steps := make([]preparedFolderStep, 0, len(plan.Steps))
	for i, step := range plan.Steps {
		manifestID, chunked, err := step.Point.ItemManifest(plan.Item.ItemName)
		if err != nil {
			return changedApprovedRestore(err)
		}
		if chunked {
			start := i * 40 / len(plan.Steps)
			r.reportRestoreProgress(reporter, start, "Staging required backup chunks")
			prepared, err := r.stageApprovedFolderChunks(ctx, plan, work.Target.Resolved, manifestID, stage, passphrase)
			if err != nil {
				return err
			}
			defer prepared.cache.Close()
			steps = append(steps, preparedFolderStep{chunks: prepared})
			continue
		}

		dir := filepath.Join(stage, fmt.Sprintf("step-%d", i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		if len(step.Objects) == 0 {
			return ErrReviewedRestoreChanged
		}
		start, end := i*40/len(plan.Steps), (i+1)*40/len(plan.Steps)
		if isPBS(plan.Destination) {
			reporter.ItemType = plan.Item.ItemType
			err = r.stagePBSItem(ctx, plan.Destination, step.Point, plan.Item.ItemName, dir, start, end, reporter, step.Objects)
		} else {
			err = r.stageRestorePointItemFrom(ctx, plan.Job, plan.Destination, step.Point, plan.Item.ItemName, dir, passphrase, start, end, reporter, step.Objects)
		}
		if err != nil {
			return approvedRestoreStorageError(ctx, err)
		}
		if err := engine.ValidateStagedFolder(ctx, dir, work.Target.Resolved); err != nil {
			return changedApprovedRestore(err)
		}
		steps = append(steps, preparedFolderStep{dir: dir})
	}
	if len(steps) == 0 {
		return ErrReviewedRestoreChanged
	}
	if err := approved.revalidateStaged(ctx); err != nil {
		return err
	}

	writes := make(map[string]os.FileInfo)
	ctx = engine.WithRestoreWrites(engine.WithReviewedFolderTarget(ctx, work.Target), writes)
	var newest *engine.TarIndex
	if listing, ok := stagedFolderIndex(steps[len(steps)-1].dir, engine.ListingSuffix); ok {
		newest = &listing
	}
	replay := engine.NewChainReplay(newest)
	for i, step := range steps {
		ctx := ctx
		if len(steps) > 1 {
			ctx = engine.WithChainStep(ctx, replay, i == len(steps)-1)
		}
		start, end := 40+i*60/len(steps), 40+(i+1)*60/len(steps)
		target := work.Target
		target.Clean = i == 0 && work.Target.Clean
		item.Settings[engine.SettingCleanDestination] = target.Clean
		progress := r.approvedFolderProgress(reporter, start, end)
		var err error
		if step.chunks != nil {
			err = folder.RestorePreparedChunked(ctx, item, target, step.chunks.manifest, step.chunks.get, progress)
		} else {
			err = folder.Restore(ctx, item, step.dir, progress)
		}
		if errors.Is(err, engine.ErrReviewedFolderTargetChanged) {
			return ErrReviewedRestoreChanged
		}
		if err != nil {
			return err
		}
	}
	if len(steps) > 1 {
		if err := work.Target.Check(); err != nil {
			return ErrReviewedRestoreChanged
		}
		pruneStagedFolder(ctx, plan.Point.ID, work.Target.Resolved, steps, writes)
	}
	if flashRoot != nil {
		res, err := flash.DisableArrayAutostartInRoot(flashRoot)
		if err != nil {
			return fmt.Errorf("applying the startArray safeguard: %w", err)
		}
		r.logArrayStartSafeguard(reporter.RunID, res)
	}
	approved.checks = append(approved.checks, FolderRestoreCompleted)
	return nil
}

// checkApprovedFlashTarget re-applies the boot-drive boundary when an
// approved request runs: the point is looked up again, so a request captured
// before the item was known as a Flash Drive Backup still cannot reach /boot.
func (r *Runner) checkApprovedFlashTarget(plan ApprovedRestorePlan, work FolderRestoreWork) error {
	_, isFlash, err := r.FlashRestorePoint(plan.Point, plan.Item.ItemName, "folder")
	if err != nil {
		return err
	}
	if !isFlash && !work.Flash {
		return flash.CheckBootRootTarget(work.Target.Resolved)
	}
	if !work.Flash || work.Target.Original {
		return errFlashInPlace
	}
	if err := checkFlashDestination(work.FlashRoot); err != nil {
		return err
	}
	return checkFlashDestination(work.Target.Resolved)
}

func (r *Runner) approvedFolderProgress(reporter restoreProgressReporter, start, end int) engine.ProgressFunc {
	return func(name string, percent int, _ string) {
		if percent < 0 {
			return
		}
		reporter.ItemName = name
		r.reportRestoreProgress(reporter, start+percent*(end-start)/100, "Restoring reviewed folder")
	}
}

type preparedFolderStep struct {
	dir    string
	chunks *preparedFolderChunks
}

func pruneStagedFolder(ctx context.Context, pointID int64, target string, steps []preparedFolderStep, writes map[string]os.FileInfo) {
	listing, ok := stagedFolderIndex(steps[len(steps)-1].dir, engine.ListingSuffix)
	if !ok {
		return
	}
	engine.RestoreWarningsFrom(ctx).KeepListedLinks("", listing)
	indexes := make([]engine.TarIndex, 0, len(steps)-1)
	for _, step := range steps[:len(steps)-1] {
		index, ok := stagedFolderIndex(step.dir, engine.IndexSuffix)
		if !ok {
			return
		}
		indexes = append(indexes, index)
	}
	root, err := safepath.OpenPinnedDir(target)
	if err != nil {
		return
	}
	defer root.Close()
	pruneRestoreWrites(root, pointID, listing, indexes, writes)
}

func stagedFolderIndex(dir, suffix string) (engine.TarIndex, bool) {
	if dir == "" {
		return engine.TarIndex{}, false
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return engine.TarIndex{}, false
	}
	for _, file := range files {
		if file.IsDir() || !contents.IsSidecar(file.Name(), suffix) {
			continue
		}
		body, err := os.Open(filepath.Join(dir, file.Name())) // #nosec G304 -- entries are enumerated in private staging
		if err != nil {
			return engine.TarIndex{}, false
		}
		index, err := engine.ReadTarIndex(body)
		_ = body.Close()
		return index, err == nil
	}
	return engine.TarIndex{}, false
}

type stagedChunk struct {
	offset int64
	length int
}

type preparedFolderChunks struct {
	manifest dedup.Manifest
	cache    *os.File
	chunks   map[dedup.ID]stagedChunk
}

func (p *preparedFolderChunks) get(id dedup.ID) ([]byte, error) {
	chunk, found := p.chunks[id]
	if !found {
		return nil, ErrReviewedRestoreChanged
	}
	data := make([]byte, chunk.length)
	_, err := p.cache.ReadAt(data, chunk.offset)
	return data, err
}

func (r *Runner) stageApprovedFolderChunks(ctx context.Context, plan ApprovedRestorePlan, target string, manifestID dedup.ID, stage, passphrase string) (*preparedFolderChunks, error) {
	adapter, err := newRunAdapter(ctx, plan.Destination, destsupport.Restore)
	if err != nil {
		return nil, approvedRestoreStorageError(ctx, err)
	}
	defer storage.CloseAdapter(adapter)
	stopOnCancel := context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) })
	defer stopOnCancel()
	repo, err := dedup.OpenRepoWithFallbackContext(ctx, r.db, adapter, plan.Destination.ID, r.serverKey, passphrase)
	if err != nil {
		return nil, approvedRestoreStorageError(ctx, err)
	}
	manifest, err := repo.GetManifest(manifestID)
	if err != nil {
		return nil, approvedRestoreStorageError(ctx, err)
	}
	if err := manifest.ValidateLinks(); err != nil {
		return nil, changedApprovedRestore(err)
	}
	cache, err := os.CreateTemp(stage, "chunks-")
	if err != nil {
		return nil, err
	}
	var complete bool
	defer func() {
		if !complete {
			_ = cache.Close()
		}
	}()
	chunks := make(map[dedup.ID]stagedChunk)
	var offset int64
	for name, entry := range manifest.Files {
		if _, err := safepath.JoinEntry(target, name, entry.IsDir); err != nil {
			return nil, changedApprovedRestore(err)
		}
		var size int64
		for _, id := range entry.Chunks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			chunk, found := chunks[id]
			if !found {
				data, err := repo.Get(id)
				if err != nil {
					return nil, approvedRestoreStorageError(ctx, err)
				}
				if _, err := cache.Write(data); err != nil {
					return nil, err
				}
				chunk = stagedChunk{offset: offset, length: len(data)}
				offset += int64(len(data))
				chunks[id] = chunk
			}
			size += int64(chunk.length)
			r.lastProgressMu.Lock()
			r.lastProgress = time.Now()
			r.lastProgressMu.Unlock()
		}
		if !entry.IsDir && size != entry.Size {
			return nil, ErrReviewedRestoreChanged
		}
	}
	storage.DiagStatsFrom(ctx).AddBytesRead(repo.SessionStats().ReadBytes)
	complete = true
	return &preparedFolderChunks{manifest: manifest, cache: cache, chunks: chunks}, nil
}
