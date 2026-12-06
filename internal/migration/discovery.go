package migration

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	maxChecksumsFileBytes = 1048576 // 1 MiB (matches upstream ABIntegrity.php)
)

var (
	// Matches upstream ABStatus::SET_PATTERN: /^ab_(\d{8}_\d{6})(-failed)?$/
	setDirPattern = regexp.MustCompile(`^ab_(\d{8}_\d{6})(-failed)?$`)

	// Matches upstream ABHelper.php flash zip pattern.
	flashBackupPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+-(flash|boot)-backup-[0-9-]+\.zip$`)

	// Matches upstream ABIntegrity.php sha256sum line format.
	checksumLinePattern = regexp.MustCompile(`^([0-9a-fA-F]{64}) [ *]([^/\\]+)$`)
)

// DefaultPluginCandidates returns the standard Unraid AppData Backup config locations.
func DefaultPluginCandidates() []PluginCandidate {
	return []PluginCandidate{
		{
			SourceKind: SourceKindAppdataBackup,
			ConfigPath: "/boot/config/plugins/appdata.backup/config.json",
		},
		{
			SourceKind: SourceKindAppdataBackupBeta,
			ConfigPath: "/boot/config/plugins/appdata.backup.beta/config.json",
		},
	}
}

// ValidateLocalPath validates an operator-supplied absolute path for manual discovery.
// It rejects control characters, relative paths, and raw ".." traversal segments.
func ValidateLocalPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path is required", ErrInvalidInput)
	}
	if err := safepath.RejectControlChars(trimmed); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%w: path must be absolute", ErrInvalidInput)
	}
	// Reject explicit traversal segments before cleaning.
	for _, seg := range strings.Split(strings.ReplaceAll(trimmed, `\`, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal is not allowed", ErrInvalidInput)
		}
	}
	return filepath.Clean(trimmed), nil
}

// openPinnedParent validates an absolute path, pins its parent directory via
// safepath.OpenPinnedDir, and returns the pinned parent handle along with the
// validated single-component leaf name.
func openPinnedParent(raw string) (*os.Root, string, error) {
	cleaned, err := ValidateLocalPath(raw)
	if err != nil {
		return nil, "", err
	}
	dir := filepath.Dir(cleaned)
	base, err := safepath.NormalizeComponent(filepath.Base(cleaned))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, "", err
	}
	root, err := safepath.OpenPinnedDir(resolvedDir)
	if err != nil {
		return nil, "", err
	}
	return root, base, nil
}

// ValidateConfigPath validates that a manually supplied config.json path exists,
// is a regular file (not a symlink or directory), and is readable.
func ValidateConfigPath(raw string) (string, error) {
	cleaned, err := ValidateLocalPath(raw)
	if err != nil {
		return "", err
	}
	parentRoot, base, err := openPinnedParent(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: config file not accessible: %w", ErrInvalidInput, err)
	}
	defer parentRoot.Close()

	info, err := parentRoot.Lstat(base)
	if err != nil {
		return "", fmt.Errorf("%w: config file not accessible: %w", ErrInvalidInput, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: config file must not be a symlink", ErrInvalidInput)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: config path must be a file, not a directory", ErrInvalidInput)
	}
	return cleaned, nil
}

// ValidateSourceDir validates that a manually supplied backup root directory
// exists, is a readable directory, and is not a symlink.
func ValidateSourceDir(raw string) (string, error) {
	cleaned, err := ValidateLocalPath(raw)
	if err != nil {
		return "", err
	}
	parentRoot, base, err := openPinnedParent(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: source directory not accessible: %w", ErrInvalidInput, err)
	}
	defer parentRoot.Close()

	info, err := parentRoot.Lstat(base)
	if err != nil {
		return "", fmt.Errorf("%w: source directory not accessible: %w", ErrInvalidInput, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: source directory must not be a symlink", ErrInvalidInput)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: source path must be a directory", ErrInvalidInput)
	}
	dirRoot, err := parentRoot.OpenRoot(base)
	if err != nil {
		return "", fmt.Errorf("%w: source directory is not readable: %w", ErrInvalidInput, err)
	}
	defer dirRoot.Close()
	if _, err := fs.ReadDir(dirRoot.FS(), "."); err != nil {
		return "", fmt.Errorf("%w: source directory is not readable: %w", ErrInvalidInput, err)
	}
	return cleaned, nil
}

// ComputeSourceIdentity returns a deterministic identifier for a migration source
// so repeated discovery calls resume the same MigrationSession idempotently.
func ComputeSourceIdentity(sourceKind, configPath string, sourceRoots []string) string {
	roots := make([]string, 0, len(sourceRoots))
	for _, r := range sourceRoots {
		if c := cleanOptionalPath(r); c != "" {
			roots = append(roots, c)
		}
	}
	sort.Strings(roots)
	h := sha256.New()
	_, _ = h.Write([]byte(sourceKind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(cleanOptionalPath(configPath)))
	for _, r := range roots {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(r))
	}
	return "appdata:" + hex.EncodeToString(h.Sum(nil))[:32]
}

// scannedSet is the read-only in-memory representation of a discovered ab_* backup set.
type scannedSet struct {
	ScheduleKey       string
	SetName           string
	SetPath           string
	OriginalTimestamp *time.Time
	SetState          string
	FlashOnly         bool
	SizeBytes         int64
	Warnings          []Warning
	Artifacts         []scannedArtifact
}

type scannedArtifact struct {
	ArtifactName   string
	ArtifactType   string
	ContainerName  string
	Compression    string
	SizeBytes      int64
	SHA256Expected string
	Available      bool
	Supported      bool
	Warnings       []Warning
}

// scanScheduleSource inventories all ab_YYYYMMDD_HHMMSS[-failed] backup sets under sourceRoot.
// It is strictly read-only and never modifies any file or directory.
func scanScheduleSource(ctx context.Context, scheduleKey, sourceRoot string) ([]scannedSet, []Warning, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, ErrOperationCancelled
	}

	cleaned := cleanOptionalPath(sourceRoot)
	if cleaned == "" {
		return nil, []Warning{{
			Code:     "empty_source_root",
			Severity: WarningSeverityWarning,
			Message:  fmt.Sprintf("Schedule %q has no backup source directory configured.", scheduleKey),
			Subject:  scheduleKey,
		}}, false, nil
	}

	parentRoot, base, err := openPinnedParent(cleaned)
	if err != nil {
		return nil, []Warning{{
			Code:     "source_unavailable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup source directory %q is currently unavailable.", cleaned),
			Subject:  scheduleKey,
		}}, false, nil
	}
	defer parentRoot.Close()

	info, err := parentRoot.Lstat(base)
	if err != nil {
		return nil, []Warning{{
			Code:     "source_unavailable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup source directory %q is currently unavailable.", cleaned),
			Subject:  scheduleKey,
		}}, false, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, []Warning{{
			Code:     "source_invalid",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup source %q is not an accessible regular directory.", cleaned),
			Subject:  scheduleKey,
		}}, false, nil
	}

	sourceDirRoot, err := parentRoot.OpenRoot(base)
	if err != nil {
		return nil, []Warning{{
			Code:     "source_unreadable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup source directory %q could not be read.", cleaned),
			Subject:  scheduleKey,
		}}, false, nil
	}
	defer sourceDirRoot.Close()

	entries, err := fs.ReadDir(sourceDirRoot.FS(), ".")
	if err != nil {
		return nil, []Warning{{
			Code:     "source_unreadable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup source directory %q could not be read.", cleaned),
			Subject:  scheduleKey,
		}}, false, nil
	}

	var sets []scannedSet
	var warnings []Warning

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, true, ErrOperationCancelled
		}
		name := entry.Name()
		matches := setDirPattern.FindStringSubmatch(name)
		if matches == nil {
			continue
		}
		setPath := filepath.Join(cleaned, name)
		fi, err := sourceDirRoot.Lstat(name)
		if err != nil {
			warnings = append(warnings, Warning{
				Code:     "set_unreadable",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Backup set %q could not be inspected.", name),
				Subject:  name,
			})
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			warnings = append(warnings, Warning{
				Code:     "set_not_directory",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Entry %q matches backup set naming but is not a regular directory.", name),
				Subject:  name,
			})
			continue
		}

		isFailed := matches[2] == "-failed"
		var origTS *time.Time
		if parsedTS, err := time.ParseInLocation("20060102_150405", matches[1], time.Local); err == nil {
			utc := parsedTS.UTC()
			origTS = &utc
		}

		s, err := scanBackupSetDir(ctx, sourceDirRoot, scheduleKey, name, setPath, origTS, isFailed)
		if err != nil {
			return nil, nil, true, err
		}
		sets = append(sets, s)
	}

	sort.Slice(sets, func(i, j int) bool {
		if sets[i].OriginalTimestamp != nil && sets[j].OriginalTimestamp != nil && !sets[i].OriginalTimestamp.Equal(*sets[j].OriginalTimestamp) {
			return sets[i].OriginalTimestamp.After(*sets[j].OriginalTimestamp)
		}
		return sets[i].SetName > sets[j].SetName
	})

	if len(sets) == 0 {
		warnings = append(warnings, Warning{
			Code:     "no_sets_found",
			Severity: WarningSeverityInfo,
			Message:  fmt.Sprintf("No AppData Backup sets (ab_YYYYMMDD_HHMMSS) were found in %q.", cleaned),
			Subject:  scheduleKey,
		})
	}

	return sets, warnings, true, nil
}

func scanBackupSetDir(ctx context.Context, sourceDirRoot *os.Root, scheduleKey, setName, setPath string, origTS *time.Time, isFailed bool) (scannedSet, error) {
	if err := ctx.Err(); err != nil {
		return scannedSet{}, ErrOperationCancelled
	}

	result := scannedSet{
		ScheduleKey:       scheduleKey,
		SetName:           setName,
		SetPath:           setPath,
		OriginalTimestamp: origTS,
	}

	setRoot, err := sourceDirRoot.OpenRoot(setName)
	if err != nil {
		result.SetState = SetStateIncomplete
		result.Warnings = append(result.Warnings, Warning{
			Code:     "set_dir_unreadable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup set directory %q could not be read.", setName),
			Subject:  setName,
		})
		return result, nil
	}
	defer setRoot.Close()

	entries, err := fs.ReadDir(setRoot.FS(), ".")
	if err != nil {
		result.SetState = SetStateIncomplete
		result.Warnings = append(result.Warnings, Warning{
			Code:     "set_dir_unreadable",
			Severity: WarningSeverityError,
			Message:  fmt.Sprintf("Backup set directory %q could not be read.", setName),
			Subject:  setName,
		})
		return result, nil
	}

	// First pass: check if checksums.sha256 exists and parse it safely.
	checksums := make(map[string]string)
	var checksumWarnings []Warning
	hasChecksums := false
	for _, entry := range entries {
		if entry.Name() == "checksums.sha256" {
			hasChecksums = true
			checksums, checksumWarnings = parseChecksumsFromRoot(setRoot, "checksums.sha256")
			break
		}
	}
	if len(checksumWarnings) > 0 {
		result.Warnings = append(result.Warnings, checksumWarnings...)
	}

	hasBackupLog := false
	seenNames := make(map[string]bool, len(entries))

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return scannedSet{}, ErrOperationCancelled
		}
		name := entry.Name()
		seenNames[name] = true

		fi, err := setRoot.Lstat(name)
		if err != nil {
			result.Artifacts = append(result.Artifacts, scannedArtifact{
				ArtifactName: name,
				ArtifactType: ArtifactTypeUnknown,
				Available:    false,
				Supported:    false,
				Warnings: []Warning{{
					Code:     "artifact_unreadable",
					Severity: WarningSeverityWarning,
					Message:  fmt.Sprintf("Artifact %q could not be inspected.", name),
					Subject:  name,
				}},
			})
			continue
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			result.Artifacts = append(result.Artifacts, scannedArtifact{
				ArtifactName: name,
				ArtifactType: ArtifactTypeUnknown,
				Available:    true,
				Supported:    false,
				Warnings: []Warning{{
					Code:     "symlink_unsupported",
					Severity: WarningSeverityWarning,
					Message:  fmt.Sprintf("Symlink %q inside backup set is unsupported and will not be followed.", name),
					Subject:  name,
				}},
			})
			continue
		}

		if fi.IsDir() {
			result.Artifacts = append(result.Artifacts, scannedArtifact{
				ArtifactName: name,
				ArtifactType: ArtifactTypeUnknown,
				Available:    true,
				Supported:    false,
				Warnings: []Warning{{
					Code:     "unexpected_subdirectory",
					Severity: WarningSeverityWarning,
					Message:  fmt.Sprintf("Unexpected subdirectory %q inside backup set is not a documented AppData Backup artifact.", name),
					Subject:  name,
				}},
			})
			continue
		}

		art := classifyArtifact(name, fi.Size())
		if art.ArtifactType == ArtifactTypeLog {
			hasBackupLog = true
		}
		if art.ArtifactType == ArtifactTypeFlashOnlyMarker {
			result.FlashOnly = true
		}
		if art.ArtifactType == ArtifactTypeChecksums && len(checksumWarnings) > 0 {
			art.Warnings = append(art.Warnings, checksumWarnings...)
		}
		if expected, ok := checksums[name]; ok {
			art.SHA256Expected = expected
		}

		result.SizeBytes += fi.Size()
		result.Artifacts = append(result.Artifacts, art)
	}

	// Surface files referenced in checksums.sha256 that are missing from disk
	// so missing artifacts remain visible instead of silently omitted.
	if hasChecksums && len(checksums) > 0 {
		var missingNames []string
		for name := range checksums {
			if !seenNames[name] {
				missingNames = append(missingNames, name)
			}
		}
		sort.Strings(missingNames)
		for _, name := range missingNames {
			art := classifyArtifact(name, 0)
			art.Available = false
			art.SHA256Expected = checksums[name]
			art.Warnings = append(art.Warnings, Warning{
				Code:     "checksum_listed_missing",
				Severity: WarningSeverityError,
				Message:  fmt.Sprintf("Artifact %q is listed in checksums.sha256 but is missing from the backup set.", name),
				Subject:  name,
			})
			result.Artifacts = append(result.Artifacts, art)
			result.Warnings = append(result.Warnings, Warning{
				Code:     "checksum_listed_missing",
				Severity: WarningSeverityWarning,
				Message:  fmt.Sprintf("Artifact %q is listed in checksums.sha256 but missing on disk.", name),
				Subject:  name,
			})
		}
	}

	sort.Slice(result.Artifacts, func(i, j int) bool {
		return result.Artifacts[i].ArtifactName < result.Artifacts[j].ArtifactName
	})

	switch {
	case isFailed:
		result.SetState = SetStateFailed
		result.Warnings = append(result.Warnings, Warning{
			Code:     "failed_backup_set",
			Severity: WarningSeverityWarning,
			Message:  "This backup set was marked as failed by AppData Backup (-failed).",
			Subject:  setName,
		})
	case !hasBackupLog:
		result.SetState = SetStateIncomplete
		result.Warnings = append(result.Warnings, Warning{
			Code:     "incomplete_backup_set",
			Severity: WarningSeverityWarning,
			Message:  "Backup set is missing backup.log and may be incomplete (interrupted run).",
			Subject:  setName,
		})
	case result.FlashOnly:
		result.SetState = SetStateFlashOnly
	default:
		result.SetState = SetStateOK
	}

	return result, nil
}

func classifyArtifact(name string, size int64) scannedArtifact {
	base := scannedArtifact{
		ArtifactName: name,
		SizeBytes:    size,
		Available:    true,
		Supported:    true,
	}

	switch name {
	case ".flash-only":
		base.ArtifactType = ArtifactTypeFlashOnlyMarker
		return base
	case "checksums.sha256":
		base.ArtifactType = ArtifactTypeChecksums
		return base
	case "backup.log":
		base.ArtifactType = ArtifactTypeLog
		return base
	case "backup.debug.log":
		base.ArtifactType = ArtifactTypeDebugLog
		return base
	case "config.json":
		base.ArtifactType = ArtifactTypeConfig
		return base
	case "vm_meta.tgz":
		base.ArtifactType = ArtifactTypeVMMetadata
		base.Compression = "gzip"
		return base
	case "extra_files.tar":
		base.ArtifactType = ArtifactTypeExtraFiles
		base.Compression = "none"
		return base
	case "extra_files.tar.gz":
		base.ArtifactType = ArtifactTypeExtraFiles
		base.Compression = "gzip"
		return base
	case "extra_files.tar.zst":
		base.ArtifactType = ArtifactTypeExtraFiles
		base.Compression = "zstd"
		return base
	}

	if flashBackupPattern.MatchString(name) {
		base.ArtifactType = ArtifactTypeFlashBackup
		base.Compression = "zip"
		return base
	}

	if strings.HasSuffix(strings.ToLower(name), ".xml") && len(name) > 4 {
		base.ArtifactType = ArtifactTypeTemplate
		return base
	}

	if containerName, comp, ok := parseContainerArchiveName(name); ok {
		base.ArtifactType = ArtifactTypeContainerArchive
		base.ContainerName = containerName
		base.Compression = comp
		return base
	}

	base.ArtifactType = ArtifactTypeUnknown
	base.Supported = false
	base.Warnings = []Warning{{
		Code:     "unknown_artifact",
		Severity: WarningSeverityWarning,
		Message:  fmt.Sprintf("Unrecognized file %q is not a documented AppData Backup artifact format.", name),
		Subject:  name,
	}}
	return base
}

func parseContainerArchiveName(name string) (containerName, compression string, ok bool) {
	switch {
	case strings.HasSuffix(name, ".tar.gz") && len(name) > len(".tar.gz"):
		return strings.TrimSuffix(name, ".tar.gz"), "gzip", true
	case strings.HasSuffix(name, ".tar.zst") && len(name) > len(".tar.zst"):
		return strings.TrimSuffix(name, ".tar.zst"), "zstd", true
	case strings.HasSuffix(name, ".tar") && len(name) > len(".tar"):
		return strings.TrimSuffix(name, ".tar"), "none", true
	default:
		return "", "", false
	}
}

// parseChecksumsFile parses checksums.sha256 following upstream ABIntegrity.php rules:
// rejects symlinks, caps file size at 1 MiB, requires plain basenames without slashes,
// and reports malformed entries as warnings without aborting valid lines.
func parseChecksumsFile(path string) (map[string]string, []Warning) {
	parentRoot, base, err := openPinnedParent(path)
	if err != nil {
		return make(map[string]string), []Warning{{
			Code:     "checksums_unreadable",
			Severity: WarningSeverityWarning,
			Message:  "checksums.sha256 could not be inspected.",
			Subject:  "checksums.sha256",
		}}
	}
	defer parentRoot.Close()
	return parseChecksumsFromRoot(parentRoot, base)
}

func parseChecksumsFromRoot(dirRoot *os.Root, filename string) (map[string]string, []Warning) {
	out := make(map[string]string)
	var warnings []Warning

	fi, err := dirRoot.Lstat(filename)
	if err != nil {
		return out, []Warning{{
			Code:     "checksums_unreadable",
			Severity: WarningSeverityWarning,
			Message:  "checksums.sha256 could not be inspected.",
			Subject:  "checksums.sha256",
		}}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return out, []Warning{{
			Code:     "checksums_invalid_file",
			Severity: WarningSeverityWarning,
			Message:  "checksums.sha256 is not a regular file and was ignored.",
			Subject:  "checksums.sha256",
		}}
	}
	if fi.Size() > maxChecksumsFileBytes {
		return out, []Warning{{
			Code:     "checksums_too_large",
			Severity: WarningSeverityWarning,
			Message:  "checksums.sha256 exceeds the 1 MiB safety limit and was ignored.",
			Subject:  "checksums.sha256",
		}}
	}

	f, err := dirRoot.Open(filename)
	if err != nil {
		return out, []Warning{{
			Code:     "checksums_unreadable",
			Severity: WarningSeverityWarning,
			Message:  "checksums.sha256 could not be opened for reading.",
			Subject:  "checksums.sha256",
		}}
	}
	defer f.Close()

	scanner := bufio.NewScanner(io.LimitReader(f, maxChecksumsFileBytes))
	lineNum := 0
	malformedCount := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := checksumLinePattern.FindStringSubmatch(line)
		if m == nil {
			malformedCount++
			continue
		}
		hashHex := strings.ToLower(m[1])
		fileName := m[2]
		if fileName == "." || fileName == ".." {
			malformedCount++
			continue
		}
		out[fileName] = hashHex
	}
	if err := scanner.Err(); err != nil {
		warnings = append(warnings, Warning{
			Code:     "checksums_read_error",
			Severity: WarningSeverityWarning,
			Message:  "Failed while reading checksums.sha256.",
			Subject:  "checksums.sha256",
		})
	}
	if malformedCount > 0 {
		warnings = append(warnings, Warning{
			Code:     "checksums_malformed_lines",
			Severity: WarningSeverityWarning,
			Message:  fmt.Sprintf("checksums.sha256 contained %d malformed or unsafe entry line(s) that were skipped.", malformedCount),
			Subject:  "checksums.sha256",
		})
	}
	return out, warnings
}
