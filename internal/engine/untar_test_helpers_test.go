package engine

import "context"

// untarDirectory extracts a tar archive from srcPath into destDir. The archive
// may be plain, gzip-compressed, or zstd-compressed — the compression layer
// is auto-detected from the leading magic bytes so legacy and new archives
// both restore correctly.
func untarDirectory(ctx context.Context, srcPath, destDir string) error {
	return untarDirectoryFiltered(ctx, srcPath, destDir, nil)
}
