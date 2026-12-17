package runner

import (
	"context"
	"fmt"
	"io"
	"log"
	"sort"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// containerImageDigestResolver is implemented by *engine.ContainerHandler for
// pre-flight inspection of each container's effective image format (#665, #875).
type containerImageDigestResolver interface {
	ResolveRunningImageDigest(ctx context.Context, containerID, containerName string) (imageTag, digestRef, fallbackReason string, inspectOK bool)
}

// resolveEffectiveContainerImageFormats determines the effective classic image
// format ("digest" vs "archive") for every backed-up (non-coordinate-only)
// container in items before BackupType resolution is finalised (#665, #875).
func (r *Runner) resolveEffectiveContainerImageFormats(ctx context.Context, job db.Job, items []db.JobItem) map[string]string {
	var containers []db.JobItem
	for _, item := range items {
		if item.ItemType == "container" && !item.IsCoordinateOnly() {
			containers = append(containers, item)
		}
	}
	if len(containers) == 0 {
		return nil
	}

	formats := make(map[string]string, len(containers))
	if !job.ContainerImageDigestOnly {
		for _, item := range containers {
			formats[item.ItemName] = db.ImageFormatArchive
		}
		return formats
	}

	h, err := r.newContainerBackupHandler()
	if err != nil {
		log.Printf("runner: job %d: pre-flight container image format check skipped (docker unavailable): %v", job.ID, err)
		return nil
	}
	if closer, ok := h.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	resolver, ok := h.(containerImageDigestResolver)
	if !ok {
		return nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, item := range containers {
		_, digestRef, _, inspectOK := resolver.ResolveRunningImageDigest(probeCtx, item.ItemID, item.ItemName)
		if !inspectOK {
			continue
		}
		if digestRef != "" {
			formats[item.ItemName] = db.ImageFormatDigest
		} else {
			formats[item.ItemName] = db.ImageFormatArchive
		}
	}
	return formats
}

// containerFormatInStep returns the recorded image format of itemName in step
// and whether step captured itemName. Legacy Restore Points without
// item_image_formats default to "archive" when they contain the item.
func containerFormatInStep(step db.RestorePoint, itemName string) (string, bool) {
	if formats := step.ItemImageFormats(); formats != nil {
		if f, ok := formats[itemName]; ok && f != "" {
			return f, true
		}
	}
	if rpContainsItem(step, itemName) {
		return db.ImageFormatArchive, true
	}
	return "", false
}

// chainImageFormatTransition reports whether any container in effectiveFormats
// would transition between archive and digest-only (or land a new digest-only
// container on a pure-archive chain) relative to parentRP's Backup Chain.
// Returning true requires promoting the run to a Full Backup (ParentRestorePointID = 0).
func (r *Runner) chainImageFormatTransition(parentRP *db.RestorePoint, effectiveFormats map[string]string) (bool, string) {
	if parentRP == nil || len(effectiveFormats) == 0 {
		return false, ""
	}
	chain, err := r.buildRestoreChain(*parentRP)
	if err != nil || len(chain) == 0 {
		return true, fmt.Sprintf("unable to walk parent chain #%d (%v)", parentRP.ID, err)
	}

	chainHasDigest := false
	for _, step := range chain {
		for _, f := range step.ItemImageFormats() {
			if f == db.ImageFormatDigest {
				chainHasDigest = true
				break
			}
		}
		if chainHasDigest {
			break
		}
	}

	names := make([]string, 0, len(effectiveFormats))
	for name := range effectiveFormats {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		wantFmt := effectiveFormats[name]
		if wantFmt == "" {
			continue
		}
		seenInChain := false
		for i := len(chain) - 1; i >= 0; i-- {
			parentFmt, captured := containerFormatInStep(chain[i], name)
			if !captured {
				continue
			}
			seenInChain = true
			if parentFmt != wantFmt {
				return true, fmt.Sprintf("container %q image format changed (%s -> %s)", name, parentFmt, wantFmt)
			}
		}
		if !seenInChain && wantFmt == db.ImageFormatDigest && !chainHasDigest {
			return true, fmt.Sprintf("container %q uses digest-only format on an archive-only parent chain", name)
		}
	}
	return false, ""
}

func capturedContainerImageFormat(result *engine.BackupResult) string {
	if result != nil {
		if fmtStr, ok := result.Meta[engine.MetaContainerImageFormat].(string); ok && fmtStr != "" {
			return fmtStr
		}
	}
	return db.ImageFormatArchive
}

// checkCapturedContainerFormatAgainstParent is a defense-in-depth guard against
// TOCTOU format changes between pre-flight and capture: an incremental or
// differential classic backup must never upload or link a container whose
// actual captured image format conflicts with its parent Backup Chain.
func (r *Runner) checkCapturedContainerFormatAgainstParent(itemName, backupType string, dedupDest bool, parentRP *db.RestorePoint, result *engine.BackupResult) error {
	if dedupDest || parentRP == nil || backupType == "full" {
		return nil
	}
	if backupType == "" {
		backupType = "chained"
	}
	actualFmt := capturedContainerImageFormat(result)
	if promoted, reason := r.chainImageFormatTransition(parentRP, map[string]string{itemName: actualFmt}); promoted {
		return fmt.Errorf("container %s image format changed during %s backup (%s); refusing to link across formats — rerun as a full backup", itemName, backupType, reason)
	}
	return nil
}

// sharedClassicFanoutParentDigest returns the previous canonical image digest
// for itemName when every healthy classic Destination in a fan-out run agrees
// on the same non-empty parent digest.
func sharedClassicFanoutParentDigest(healthy []*fanoutTarget, itemName string) (string, bool) {
	var shared string
	for _, t := range healthy {
		if t.dest.DedupEnabled {
			continue
		}
		if t.bt.ParentRP == nil {
			return "", false
		}
		d := t.bt.ParentRP.ItemImageDigests()[itemName]
		if d == "" {
			return "", false
		}
		if shared == "" {
			shared = d
		} else if d != shared {
			return "", false
		}
	}
	return shared, shared != ""
}
