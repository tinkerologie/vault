package migration

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	// DefaultBrowseLimit is the default page size returned by BrowseArtifactContents.
	DefaultBrowseLimit = 200
	// MaxBrowseLimit caps the maximum entries returned in a single page.
	MaxBrowseLimit = 2000
	// MaxArchiveEntries bounds total entries scanned in a single archive to prevent tar/zip bombs.
	MaxArchiveEntries = 100000
)

// BrowseOptions controls prefix filtering and pagination when browsing an archive.
type BrowseOptions struct {
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

// ArchiveEntry describes one validated member inside a legacy archive.
type ArchiveEntry struct {
	Path            string    `json:"path"`
	OriginalPath    string    `json:"original_path,omitempty"`
	HadLeadingSlash bool      `json:"had_leading_slash"`
	Type            string    `json:"type"` // "file" | "dir" | "symlink" | "hardlink"
	LinkTarget      string    `json:"link_target,omitempty"`
	Size            int64     `json:"size"`
	Mode            string    `json:"mode"`
	ModTime         time.Time `json:"mod_time,omitempty"`
}

// BrowseResult is returned by GET /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/contents.
type BrowseResult struct {
	SessionID    int64          `json:"session_id"`
	ArtifactID   int64          `json:"artifact_id"`
	ArtifactName string         `json:"artifact_name"`
	ArtifactType string         `json:"artifact_type"`
	Compression  string         `json:"compression"`
	TotalEntries int            `json:"total_entries"`
	Offset       int            `json:"offset"`
	Limit        int            `json:"limit"`
	Truncated    bool           `json:"truncated"`
	Entries      []ArchiveEntry `json:"entries"`
}

// IsBrowsableArtifactType reports whether an artifact type supports safe archive browsing.
func IsBrowsableArtifactType(artifactType string) bool {
	switch artifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles, ArtifactTypeVMMetadata, ArtifactTypeFlashBackup:
		return true
	default:
		return false
	}
}

// BrowseArtifactContents inspects a supported legacy archive in read-only mode, validates
// every member against traversal, absolute-target, link-escape, and collision rules,
// and returns a bounded page of safe entry metadata.
func (s *Service) BrowseArtifactContents(ctx context.Context, sessionID, artifactID int64, opts BrowseOptions) (BrowseResult, error) {
	if err := ctx.Err(); err != nil {
		return BrowseResult{}, ErrOperationCancelled
	}

	if opts.Offset < 0 {
		return BrowseResult{}, fmt.Errorf("%w: offset must be >= 0", ErrInvalidInput)
	}
	if opts.Limit < 0 {
		return BrowseResult{}, fmt.Errorf("%w: limit must be >= 0", ErrInvalidInput)
	}
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultBrowseLimit
	}
	if limit > MaxBrowseLimit {
		limit = MaxBrowseLimit
	}

	normPrefix, err := normalizeBrowsePrefix(opts.Prefix)
	if err != nil {
		return BrowseResult{}, err
	}

	if _, err := s.db.GetMigrationSession(ctx, sessionID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return BrowseResult{}, ErrNotFound
		}
		return BrowseResult{}, err
	}

	art, err := s.db.GetMigrationArtifact(ctx, artifactID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return BrowseResult{}, ErrNotFound
		}
		return BrowseResult{}, err
	}
	if art.SessionID != sessionID {
		return BrowseResult{}, ErrNotFound
	}
	if !IsBrowsableArtifactType(art.ArtifactType) {
		return BrowseResult{}, fmt.Errorf("%w: %s (%s)", ErrUnsupportedArtifact, art.ArtifactName, art.ArtifactType)
	}

	set, err := s.db.GetMigrationSet(ctx, art.SetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return BrowseResult{}, ErrNotFound
		}
		return BrowseResult{}, err
	}

	fullPath := filepath.Join(set.SetPath, art.ArtifactName)
	fi, err := os.Lstat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return BrowseResult{}, fmt.Errorf("%w: artifact %q is missing on disk", ErrSourceNotFound, art.ArtifactName)
		}
		return BrowseResult{}, fmt.Errorf("stat artifact %q: %w", art.ArtifactName, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return BrowseResult{}, fmt.Errorf("%w: artifact %q is not a regular file", ErrHostileArchive, art.ArtifactName)
	}

	allowLeadingSlash := art.ArtifactType == ArtifactTypeContainerArchive || art.ArtifactType == ArtifactTypeExtraFiles

	var allEntries []ArchiveEntry
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles, ArtifactTypeVMMetadata:
		allEntries, err = browseTarArchive(ctx, fullPath, art.Compression, allowLeadingSlash)
	case ArtifactTypeFlashBackup:
		allEntries, err = browseZipArchive(ctx, fullPath)
	default:
		return BrowseResult{}, ErrUnsupportedArtifact
	}
	if err != nil {
		return BrowseResult{}, err
	}

	var matched []ArchiveEntry
	if normPrefix == "" {
		matched = allEntries
	} else {
		matched = make([]ArchiveEntry, 0, len(allEntries))
		for _, e := range allEntries {
			if e.Path == normPrefix || strings.HasPrefix(e.Path, normPrefix+"/") {
				matched = append(matched, e)
			}
		}
	}

	total := len(matched)
	start := opts.Offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	page := matched[start:end]
	if page == nil {
		page = []ArchiveEntry{}
	}

	return BrowseResult{
		SessionID:    sessionID,
		ArtifactID:   artifactID,
		ArtifactName: art.ArtifactName,
		ArtifactType: art.ArtifactType,
		Compression:  art.Compression,
		TotalEntries: total,
		Offset:       opts.Offset,
		Limit:        limit,
		Truncated:    end < total,
		Entries:      page,
	}, nil
}

func normalizeBrowsePrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if err := safepath.RejectControlChars(trimmed); err != nil {
		return "", fmt.Errorf("%w: invalid prefix: %w", ErrInvalidInput, err)
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("%w: prefix must not contain backslashes", ErrInvalidInput)
	}
	stripped := strings.Trim(trimmed, "/")
	if stripped == "" {
		return "", nil
	}
	for _, seg := range strings.Split(stripped, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: prefix must not contain path traversal", ErrInvalidInput)
		}
	}
	rel, err := safepath.NormalizeRelative(stripped, false)
	if err != nil {
		return "", fmt.Errorf("%w: invalid prefix: %w", ErrInvalidInput, err)
	}
	return filepath.ToSlash(rel), nil
}

func openCompressedReader(ctx context.Context, src io.Reader, compression string) (io.Reader, func(), error) {
	reader := io.Reader(ctxReader{ctx: ctx, r: src})
	switch compression {
	case "none", "":
		return reader, func() {}, nil
	case "gzip":
		gr, err := gzip.NewReader(reader)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, func() {}, ErrOperationCancelled
			}
			return nil, func() {}, fmt.Errorf("open gzip archive: %w", err)
		}
		return ctxReader{ctx: ctx, r: gr}, func() { _ = gr.Close() }, nil
	case "zstd":
		zr, err := zstd.NewReader(reader)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, func() {}, ErrOperationCancelled
			}
			return nil, func() {}, fmt.Errorf("open zstd archive: %w", err)
		}
		return ctxReader{ctx: ctx, r: zr}, func() { zr.Close() }, nil
	default:
		return nil, func() {}, fmt.Errorf("%w: unsupported compression %q", ErrUnsupportedArtifact, compression)
	}
}

func browseTarArchive(ctx context.Context, archivePath, compression string, allowLeadingSlash bool) ([]ArchiveEntry, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	reader, closeReader, err := openCompressedReader(ctx, f, compression)
	if err != nil {
		return nil, err
	}
	defer closeReader()

	tr := tar.NewReader(reader)
	seen := make(map[string]struct{})
	var entries []ArchiveEntry

	for {
		if err := ctx.Err(); err != nil {
			return nil, ErrOperationCancelled
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, ErrOperationCancelled
			}
			return nil, fmt.Errorf("read tar header: %w", err)
		}

		// Ignore PAX metadata pseudo-headers.
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		if len(entries) >= MaxArchiveEntries {
			return nil, fmt.Errorf("%w: archive exceeds maximum entry limit (%d)", ErrHostileArchive, MaxArchiveEntries)
		}

		var entryType string
		switch hdr.Typeflag {
		case tar.TypeReg:
			entryType = "file"
		case tar.TypeDir:
			entryType = "dir"
		case tar.TypeSymlink:
			entryType = "symlink"
		case tar.TypeLink:
			entryType = "hardlink"
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, fmt.Errorf("%w: unsafe special file entry %q", ErrHostileArchive, hdr.Name)
		default:
			return nil, fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrHostileArchive, string(hdr.Typeflag), hdr.Name)
		}

		normPath, hadLeading, skipRoot, err := validateArchiveMemberPath(hdr.Name, entryType == "dir", allowLeadingSlash)
		if err != nil {
			return nil, err
		}
		if skipRoot {
			continue
		}

		if _, dup := seen[normPath]; dup {
			return nil, fmt.Errorf("%w: duplicate target path collision %q", ErrHostileArchive, normPath)
		}
		seen[normPath] = struct{}{}

		linkTarget := ""
		switch entryType {
		case "symlink":
			if err := validateSymlinkTarget(normPath, hdr.Linkname); err != nil {
				return nil, err
			}
			linkTarget = hdr.Linkname
		case "hardlink":
			if err := validateHardlinkTarget(hdr.Linkname, allowLeadingSlash); err != nil {
				return nil, err
			}
			linkTarget = hdr.Linkname
		}

		entries = append(entries, ArchiveEntry{
			Path:            normPath,
			OriginalPath:    hdr.Name,
			HadLeadingSlash: hadLeading,
			Type:            entryType,
			LinkTarget:      linkTarget,
			Size:            hdr.Size,
			Mode:            fs.FileMode(hdr.Mode).Perm().String(),
			ModTime:         hdr.ModTime.UTC(),
		})
	}

	return entries, nil
}

func browseZipArchive(ctx context.Context, archivePath string) ([]ArchiveEntry, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	if len(zr.File) > MaxArchiveEntries {
		return nil, fmt.Errorf("%w: archive exceeds maximum entry limit (%d)", ErrHostileArchive, MaxArchiveEntries)
	}

	seen := make(map[string]struct{}, len(zr.File))
	entries := make([]ArchiveEntry, 0, len(zr.File))

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, ErrOperationCancelled
		}
		mode := f.Mode()
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/")
		isSymlink := mode&os.ModeSymlink != 0

		// Flash .zip archives must NEVER contain absolute leading-slash paths.
		normPath, hadLeading, skipRoot, err := validateArchiveMemberPath(f.Name, isDir, false)
		if err != nil {
			return nil, err
		}
		if skipRoot {
			continue
		}

		if _, dup := seen[normPath]; dup {
			return nil, fmt.Errorf("%w: duplicate target path collision %q", ErrHostileArchive, normPath)
		}
		seen[normPath] = struct{}{}

		entryType := "file"
		linkTarget := ""
		if isSymlink {
			entryType = "symlink"
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("read zip symlink target: %w", err)
			}
			targetBytes, readErr := io.ReadAll(io.LimitReader(rc, 4096))
			_ = rc.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read zip symlink target: %w", readErr)
			}
			linkTarget = string(targetBytes)
			if err := validateSymlinkTarget(normPath, linkTarget); err != nil {
				return nil, err
			}
		} else if isDir {
			entryType = "dir"
		}

		entries = append(entries, ArchiveEntry{
			Path:            normPath,
			OriginalPath:    f.Name,
			HadLeadingSlash: hadLeading,
			Type:            entryType,
			LinkTarget:      linkTarget,
			Size:            int64(f.UncompressedSize64),
			Mode:            mode.Perm().String(),
			ModTime:         f.Modified.UTC(),
		})
	}

	return entries, nil
}

// validateArchiveMemberPath validates a raw tar/zip member name and returns the normalized
// relative slash-separated path. It strictly rejects control chars, backslashes, Windows
// drive prefixes, ".." traversal segments, and unexpected leading slashes.
func validateArchiveMemberPath(raw string, isDir bool, allowLeadingSlash bool) (normPath string, hadLeadingSlash bool, skipRoot bool, err error) {
	if raw == "" {
		return "", false, false, fmt.Errorf("%w: empty archive entry path", ErrHostileArchive)
	}
	if err := safepath.RejectControlChars(raw); err != nil {
		return "", false, false, fmt.Errorf("%w: control character in entry path: %w", ErrHostileArchive, err)
	}
	if strings.Contains(raw, `\`) {
		return "", false, false, fmt.Errorf("%w: backslash traversal or separator in entry %q", ErrHostileArchive, raw)
	}

	hadLeadingSlash = strings.HasPrefix(raw, "/")
	if hadLeadingSlash && !allowLeadingSlash {
		return "", true, false, fmt.Errorf("%w: unexpected absolute target path %q", ErrHostileArchive, raw)
	}

	trimmed := raw
	if hadLeadingSlash {
		trimmed = strings.TrimLeft(trimmed, "/")
	}
	trimmed = strings.TrimRight(trimmed, "/")

	// Reject Windows drive-letter paths (e.g. C:/foo).
	if len(trimmed) >= 2 && trimmed[1] == ':' && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) {
		return "", hadLeadingSlash, false, fmt.Errorf("%w: drive-letter target path %q", ErrHostileArchive, raw)
	}

	if trimmed == "" || trimmed == "." {
		if isDir {
			return ".", hadLeadingSlash, true, nil
		}
		return "", hadLeadingSlash, false, fmt.Errorf("%w: non-directory entry points to archive root %q", ErrHostileArchive, raw)
	}

	// Reject explicit ".." segments before cleaning so /mnt/../.. or /../evil is always caught.
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", hadLeadingSlash, false, fmt.Errorf("%w: path traversal segment in entry %q", ErrHostileArchive, raw)
		}
	}

	rel, err := safepath.NormalizeRelative(trimmed, false)
	if err != nil {
		return "", hadLeadingSlash, false, fmt.Errorf("%w: unsafe entry path %q: %w", ErrHostileArchive, raw, err)
	}
	return filepath.ToSlash(rel), hadLeadingSlash, false, nil
}

// validateSymlinkTarget ensures a symlink target is relative and resolves inside the archive root.
func validateSymlinkTarget(entryNormPath, target string) error {
	if target == "" {
		return fmt.Errorf("%w: empty symlink target for %q", ErrHostileArchive, entryNormPath)
	}
	if err := safepath.RejectControlChars(target); err != nil {
		return fmt.Errorf("%w: control character in symlink target for %q", ErrHostileArchive, entryNormPath)
	}
	if strings.Contains(target, `\`) {
		return fmt.Errorf("%w: backslash in symlink target for %q", ErrHostileArchive, entryNormPath)
	}
	if strings.HasPrefix(target, "/") {
		return fmt.Errorf("%w: absolute symlink target %q for %q", ErrHostileArchive, target, entryNormPath)
	}
	parent := path.Dir(entryNormPath)
	if parent == "." {
		parent = ""
	}
	resolved := path.Clean(path.Join(parent, target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return fmt.Errorf("%w: symlink target %q escapes root from %q", ErrHostileArchive, target, entryNormPath)
	}
	return nil
}

// validateHardlinkTarget ensures a tar hardlink target stays within the archive root.
func validateHardlinkTarget(target string, allowLeadingSlash bool) error {
	_, _, skipRoot, err := validateArchiveMemberPath(target, false, allowLeadingSlash)
	if err != nil {
		return fmt.Errorf("%w: unsafe hardlink target %q", ErrHostileArchive, target)
	}
	if skipRoot {
		return fmt.Errorf("%w: hardlink target %q points to root", ErrHostileArchive, target)
	}
	return nil
}
