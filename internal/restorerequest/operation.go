// Package restorerequest records the operation an assistant proposes and
// provides owner-scoped and operator review views.
package restorerequest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/recovery"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
)

type Input struct {
	JobID          int64  `json:"job_id" jsonschema:"Job ID"`
	RestorePointID int64  `json:"restore_point_id" jsonschema:"Exact Restore Point ID"`
	ItemName       string `json:"item_name" jsonschema:"Exact name of the whole Backup Item"`
	ItemType       string `json:"item_type,omitempty" jsonschema:"Backup Item type: folder, container, or vm. Defaults to folder."`
	WriteMode      string `json:"write_mode" jsonschema:"replace or merge. VM restores require replace."`
	Destination    string `json:"destination,omitempty" jsonschema:"Alternate restore location. Omit to use the configured original location"`
}

type Operation struct {
	Review
	Input          Input  `json:"input"`
	StorageDestID  int64  `json:"storage_dest_id"`
	SourceAnchor   string `json:"source_anchor,omitempty"`
	SourceDigest   string `json:"source_digest"`
	WorkDigest     string `json:"work_digest,omitempty"`
	ConfiguredPath string `json:"configured_path,omitempty"`
	ResolvedPath   string `json:"resolved_path,omitempty"`
	plan           runner.ApprovedRestorePlan
	// typeReviewPending marks a classic container request whose only
	// item-type reasons come from Unknown evidence that the saved
	// configuration review can settle (backups made before item_types).
	typeReviewPending bool
}

type Review struct {
	JobName                string                          `json:"job_name"`
	Item                   runner.ItemSelection            `json:"item"`
	RestorePoint           runner.PointIdentity            `json:"restore_point"`
	Membership             runner.Status                   `json:"membership"`
	ItemTypeEvidence       runner.Status                   `json:"item_type_evidence"`
	Chain                  runner.RecoveryChain            `json:"chain"`
	Verification           runner.RecoveryVerification     `json:"verification"`
	Eligible               bool                            `json:"eligible_for_approval"`
	Reasons                []string                        `json:"ineligibility_reasons"`
	Warnings               []string                        `json:"warnings"`
	TargetChoice           string                          `json:"target_choice"`
	WriteMode              string                          `json:"write_mode"`
	EffectiveWriteMode     string                          `json:"effective_write_mode"`
	Container              *engine.ContainerRestoreEffects `json:"container,omitempty"`
	VM                     *engine.VMRestoreEffects        `json:"vm,omitempty"`
	ManualRestoreRequired  bool                            `json:"manual_restore_required,omitempty"`
	RequiresMetadataReview bool                            `json:"requires_metadata_review,omitempty"`
	RequiresPassphrase     bool                            `json:"requires_passphrase,omitempty"`
	Effects                []string                        `json:"effects"`
}

// capture resolves the reviewed operation. It reads catalog records and
// bounded storage metadata, with no Runner admission or workload writes.
func (s *Service) capture(ctx context.Context, in Input, passphrase string) (Operation, error) {
	database := s.db
	itemType := in.ItemType
	if itemType == "" {
		itemType = "folder"
	}
	item := runner.ItemSelection{ItemType: itemType, ItemName: in.ItemName}
	component, err := safepath.NormalizeComponent(in.ItemName)
	if in.JobID <= 0 || in.RestorePointID <= 0 || item.Validate() != nil || err != nil || component != in.ItemName {
		return Operation{}, Invalid("provide a Job, Restore Point and exact Backup Item name")
	}
	if in.WriteMode != "replace" && in.WriteMode != "merge" {
		return Operation{}, Invalid("write_mode must be replace or merge")
	}
	point, err := database.GetRestorePointContext(ctx, in.RestorePointID)
	if err != nil {
		return Operation{}, fmt.Errorf("loading Restore Point %d: %w", in.RestorePointID, err)
	}
	if point.JobID != in.JobID {
		return Operation{}, Invalid("Restore Point does not belong to the selected Job")
	}
	job, err := database.GetJobContext(ctx, in.JobID)
	if err != nil {
		return Operation{}, fmt.Errorf("loading Job %d: %w", in.JobID, err)
	}
	op := Operation{
		Input: in, StorageDestID: db.EffectiveStorageDestID(point, job),
		plan: runner.ApprovedRestorePlan{Job: job, Point: point, Item: item},
		Review: Review{
			JobName: job.Name, Item: item, RestorePoint: runner.IdentifyPoint(point), Reasons: []string{},
			TargetChoice: "original", WriteMode: in.WriteMode, EffectiveWriteMode: in.WriteMode,
		},
	}
	if itemType == "vm" {
		err = op.captureVM(ctx, s.runner, passphrase)
	} else {
		err = s.captureClassic(ctx, &op, passphrase)
	}
	if errors.Is(err, runner.ErrRestorePassphrase) && passphrase == "" {
		op.RequiresMetadataReview = true
		op.Reasons = append(op.Reasons, "backup_metadata_locked")
	} else if err != nil {
		return Operation{}, fmt.Errorf("capturing %s Restore Request: %w", itemType, err)
	}
	op.RequiresPassphrase = op.RequiresPassphrase || op.RequiresMetadataReview || op.plan.RequiresPassphrase()
	op.Eligible = len(op.Reasons) == 0
	return op, nil
}

func (s *Service) captureClassic(ctx context.Context, op *Operation, passphrase string) error {
	database := s.db
	itemType := op.Item.ItemType
	evidence, err := recovery.GetEvidence(ctx, database, op.plan.Point.ID, op.Item)
	if err != nil {
		return fmt.Errorf("reading Restore Point evidence: %w", err)
	}
	if evidence.Membership == runner.Missing || evidence.ItemTypeEvidence == runner.Missing {
		return Invalid("the selected Restore Point does not contain that Backup Item")
	}
	op.Membership, op.ItemTypeEvidence = evidence.Membership, evidence.ItemTypeEvidence
	op.Chain, op.Verification, op.Warnings = evidence.Chain, evidence.Verification, evidence.Warnings
	if evidence.Membership != runner.Confirmed {
		op.Reasons = append(op.Reasons, "membership_unknown")
	} else if evidence.ItemTypeEvidence != runner.Confirmed {
		reason := "item_type_unconfirmed"
		if itemType == "folder" {
			reason = "folder_type_unconfirmed"
		}
		op.Reasons = append(op.Reasons, reason)
	}
	if evidence.Chain.Status != runner.Confirmed {
		op.Reasons = append(op.Reasons, "chain_unconfirmed")
	}
	op.typeReviewPending = itemType == "container" && containerTypeReviewable(evidence)
	for _, step := range evidence.Chain.Steps {
		// A classic Docker listing can give us the exact storage objects
		// without knowing which mounts they cover. Resolve that here from
		// the saved configuration before the request can be approved.
		if step.DataRequired && step.Artifacts != runner.Confirmed && !step.ContainerVolumesUnresolved(itemType) {
			op.Reasons = appendOnce(op.Reasons, "required_data_unusable")
		}
		if step.DataRequired && step.ItemTypeEvidence != runner.Confirmed {
			reason := "required_item_type_unconfirmed"
			if itemType == "folder" {
				reason = "required_folder_type_unconfirmed"
			}
			op.Reasons = appendOnce(op.Reasons, reason)
		}
	}
	op.SourceDigest, err = captureSource(ctx, database, op)
	if err != nil {
		return fmt.Errorf("binding Restore Request source: %w", err)
	}
	switch itemType {
	case "folder":
		err = op.captureTarget(ctx, database)
	case "container":
		err = op.captureContainer(ctx, s.runner, passphrase)
	default:
		return Invalid("unsupported Restore Request item type")
	}
	return err
}

// containerTypeReviewable reports whether every unconfirmed item type on a
// classic container request is Unknown rather than contradicted, on a step
// whose storage objects the saved configuration review will read. Only then
// can that review establish the type; a recorded conflicting type cannot be
// overridden by it.
func containerTypeReviewable(evidence runner.RecoveryEvidence) bool {
	if evidence.ItemTypeEvidence == runner.Missing {
		return false
	}
	for _, step := range evidence.Chain.Steps {
		if !step.DataRequired || step.ItemTypeEvidence == runner.Confirmed {
			continue
		}
		if step.ItemTypeEvidence != runner.Unknown || !step.ContainerVolumesUnresolved("container") {
			return false
		}
	}
	return true
}

func appendOnce(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

// captureSource binds catalog provenance without retaining raw point metadata,
// storage paths, or storage credentials in the request ledger.
func captureSource(ctx context.Context, database *db.DB, op *Operation) (string, error) {
	digest := sha256.New()
	encoder := json.NewEncoder(digest)
	dest, err := database.GetStorageDestinationContext(ctx, op.StorageDestID)
	switch {
	case errors.Is(err, db.ErrNotFound):
		op.Reasons = appendOnce(op.Reasons, "required_data_unusable")
	case err != nil:
		return "", fmt.Errorf("loading storage destination: %w", err)
	}
	op.plan.Destination = dest
	if err := encoder.Encode([]any{dest.ID, dest.Type, dest.Config, dest.DedupEnabled, op.plan.Job.Compression}); err != nil {
		return "", fmt.Errorf("digesting storage destination: %w", err)
	}
	for _, step := range op.Chain.Steps {
		point, err := database.GetRestorePointContext(ctx, step.RestorePointID)
		if errors.Is(err, db.ErrNotFound) {
			op.Reasons = appendOnce(op.Reasons, "chain_unconfirmed")
			continue
		}
		if err != nil {
			return "", fmt.Errorf("loading chain Restore Point %d: %w", step.RestorePointID, err)
		}
		if err := encoder.Encode([]any{point, step.ClassicObjects}); err != nil {
			return "", fmt.Errorf("digesting chain Restore Point %d: %w", step.RestorePointID, err)
		}
		if step.DataRequired {
			op.plan.Steps = append(op.plan.Steps, runner.ApprovedRestoreStep{Point: point, Objects: step.ClassicObjects})
		}
		if point.ID == op.plan.Point.ID {
			op.plan.Point = point
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (op *Operation) captureTarget(ctx context.Context, database *db.DB) error {
	target := op.Input.Destination
	original := target == ""
	items, err := database.GetJobItemsContext(ctx, op.Input.JobID)
	if err != nil {
		return fmt.Errorf("loading Job items: %w", err)
	}
	inJob := false
	for _, item := range items {
		if item.ItemType == "folder" && item.ItemName == op.Item.ItemName {
			inJob = true
			if original && !runner.AmbiguousOriginalLocation(items, item.ItemName, item.ItemType) {
				settings, err := item.ParsedSettings()
				if err == nil {
					target, _ = settings["path"].(string)
				}
			}
			break
		}
	}
	if original {
		op.ConfiguredPath = target
	} else {
		op.TargetChoice = "alternate"
	}
	flashOpts, isFlash, err := op.flashPoint(ctx, database)
	if err != nil {
		return err
	}
	flashRoot := ""
	if isFlash {
		// A Flash Drive Backup never goes back onto the live boot drive. Its
		// original location always is that drive, so such a request cannot
		// be approved; an alternate location must be off the boot drive and
		// receives the backup in boot-drive layout.
		if original {
			op.Reasons = append(op.Reasons, "flash_boot_overwrite")
		} else if flash.CheckRestoreTarget(target) != nil {
			return Invalid("a Flash Drive Backup cannot be restored onto the boot drive; choose a staging folder under /mnt or /tmp, or download the bootable ZIP in Vault")
		} else {
			flashRoot = target
			target = flashOpts.ExtractionDir(target)
		}
	}
	if !isFlash && !original && !inJob && flash.CheckRestoreTarget(target) != nil {
		// A folder no longer in the Job may be an older Flash Drive Backup
		// whose item was renamed or removed; Vault cannot tell from the
		// Restore Point alone, so it keeps it off the boot drive.
		return Invalid("this folder is no longer in the Job, so Vault cannot confirm it is not a Flash Drive Backup; choose a staging folder under /mnt or /tmp")
	}
	if !isFlash && target != "" && flash.CheckBootRootTarget(target) != nil {
		// No folder goes over the boot drive, its config folder or a folder
		// that holds them. This also covers an older Flash Drive Backup
		// whose Job item has since lost the preset.
		if !original {
			return Invalid("a restore cannot write over the boot drive (/boot), its config folder or a folder that contains them; choose a staging folder under /mnt or /tmp")
		}
		op.Reasons = append(op.Reasons, "boot_drive_target")
	}
	// The path of an imported Job is a claim of the backup, see
	// engine.WithPathFromOtherServer.
	point, err := database.GetRestorePoint(op.RestorePoint.ID)
	if err != nil {
		return fmt.Errorf("reading restore point %d: %w", op.RestorePoint.ID, err)
	}
	imported := point.ImportedFromPBS()
	trusted := original && !imported
	if target == "" {
		op.Reasons = append(op.Reasons, "original_target_unknown")
	} else {
		resolved, err := engine.ResolveFolderRestoreTarget(target, trusted)
		if err == nil && imported {
			err = engine.CheckOtherServerFolderTarget(target)
		}
		if err != nil {
			if !original {
				return Invalid("alternate restore location is outside the allowed folder restore policy")
			}
			op.Reasons = append(op.Reasons, "original_target_disallowed")
		} else {
			op.ResolvedPath = resolved
			if op.WriteMode == "replace" && !engine.CanClearRestoreTarget(resolved) {
				op.EffectiveWriteMode = "merge"
				op.Warnings = append(op.Warnings, "target_too_shallow_to_clear")
			}
		}
	}
	op.plan.Work = runner.FolderRestoreWork{Target: engine.ReviewedFolderTarget{
		Configured: target, Resolved: op.ResolvedPath, Original: trusted, Clean: op.EffectiveWriteMode == "replace",
	}, Flash: isFlash, FlashRoot: flashRoot}
	if isFlash {
		op.Warnings = append(op.Warnings, "flash_start_array_disabled")
	}
	if op.EffectiveWriteMode == "replace" {
		op.Effects = []string{"clear_target_contents", "write_backed_up_entries"}
	} else {
		op.Effects = []string{"overwrite_matching_entries", "keep_unrelated_entries"}
	}
	if slices.ContainsFunc(op.Chain.Steps, func(step runner.RecoveryChainStep) bool {
		return step.DataRequired && step.RestorePointID != op.RestorePoint.ID
	}) {
		op.Effects = append(op.Effects, "prune_replayed_entries")
	}
	return nil
}

// flashPoint reports whether the requested item is a Flash Drive Backup,
// including legacy points recognised through the Job's flash-preset item.
func (op *Operation) flashPoint(ctx context.Context, database *db.DB) (flash.Options, bool, error) {
	items, err := database.GetJobItemsContext(ctx, op.Input.JobID)
	if err != nil {
		return flash.Options{}, false, fmt.Errorf("loading Job items: %w", err)
	}
	opts, ok := flash.FromRestorePoint(op.plan.Point, op.Item.ItemName, items)
	return opts, ok, nil
}

// Invalid exposes only a fixed, user-actionable validation message.
type Invalid string

func (e Invalid) Error() string { return string(e) }

func validRequestID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil && strings.ToLower(id) == id
}

// sourceProbeUnavailable distinguishes missing or changed evidence from a
// temporary inability to read it. Exact classic objects can be checked by
// the workload planner even when the catalog alone cannot establish coverage.
func (op Operation) sourceProbeUnavailable() bool {
	if op.Chain.Reason == "catalog_unavailable" || slices.Contains(op.Reasons, "vm_host_unavailable") {
		return true
	}
	if op.Chain.Status != runner.Confirmed {
		return false
	}
	unavailable := false
	for _, step := range op.Chain.Steps {
		if !step.DataRequired {
			continue
		}
		switch step.Artifacts {
		case runner.Missing, runner.Broken:
			return false
		case runner.Unknown:
			unavailable = unavailable || len(step.ClassicObjects) == 0
		}
	}
	return unavailable
}
