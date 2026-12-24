package engine

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/tinkerologie/vault/internal/bounded"
)

// TarIndex describes the contents of a tar archive (plain or compressed) for
// the partial-restore "Restore specific files…" feature. It is written as a
// JSON sidecar next to the archive at backup time and consumed by the API
// handler that powers the restore wizard's file picker.
type TarIndex struct {
	Version int             `json:"version"`
	Archive string          `json:"archive"` // basename of the archive this index describes
	Files   []TarIndexEntry `json:"files"`
	// LinksMarked is set in an effective listing whose symbolic links all
	// carry IsSymlink. Without it an unmarked entry may be a link, because
	// earlier releases did not say. Earlier releases ignore the field.
	LinksMarked bool `json:"links_marked,omitempty"`
}

// TarIndexEntry is one tar header's user-visible metadata. We deliberately
// avoid recording xattrs / link targets / device numbers etc — the file
// picker only needs path + size + mode + modtime to render meaningfully.
type TarIndexEntry struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`    // octal string e.g. "0644"
	ModTime string `json:"modtime"` // RFC3339
	IsDir   bool   `json:"is_dir,omitempty"`
	// IsSymlink marks a symbolic-link entry. A symlink's tar header records
	// size 0 while its on-disk Lstat size is the length of its target, so
	// without this the chain-restore prune cannot tell a resurrected symlink
	// from a file it does not own and leaves it behind (issue #345 review
	// feedback). Absent in sidecars written before this field existed, which
	// leaves those backups' symlinks unpruned exactly as before.
	IsSymlink bool `json:"is_symlink,omitempty"`
	// SQLiteSnapshot marks, in an effective listing, a database the backup
	// holds as a verified SQLite Online Backup snapshot (#791). The next
	// differential relies on it to skip an unchanged database safely.
	SQLiteSnapshot bool `json:"sqlite_snapshot,omitempty"`
	// UID and GID are the numeric owner, in an effective listing only. A
	// Deduplicated Destination delivered from a staged capture takes them for
	// the files it carries forward. Nil when not recorded.
	UID *int `json:"uid,omitempty"`
	GID *int `json:"gid,omitempty"`
}

const tarIndexVersion = 1

// IndexSuffix is appended to an archive path to derive the sidecar filename:
// data.tar.zst -> data.tar.zst.index.json. The fixed suffix keeps the
// runner-side encryption pipeline simple: the index is just another regular
// file in the staging dir and gets uploaded (and encrypted if the job has
// encryption) automatically.
const IndexSuffix = ".index.json"

// WriteTarIndex opens the tar archive at archivePath (plain, gzip, or zstd),
// walks its entries, and writes a JSON index sidecar at
// `archivePath + IndexSuffix`. Returns an error if the archive cannot be
// read; existing index files are overwritten.
//
// This is best-effort from the engine's perspective — callers may log and
// ignore failures so a transient read error never fails a successful
// backup. The restore path falls back to whole-archive extract when no
// index is present.
func WriteTarIndex(archivePath string) error {
	f, err := os.Open(archivePath) // #nosec G304 — archivePath is engine-controlled tmpDir
	if err != nil {
		return fmt.Errorf("opening archive for indexing: %w", err)
	}
	defer f.Close()

	dr, closer, err := detectingReader(f)
	if err != nil {
		return fmt.Errorf("opening decompressor for indexing: %w", err)
	}
	defer func() { _ = closer() }()

	tr := tar.NewReader(dr)
	index := TarIndex{
		Version: tarIndexVersion,
		Archive: baseName(archivePath),
		Files:   make([]TarIndexEntry, 0, 64),
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar entry for indexing: %w", err)
		}
		// Skip the pax metadata records, which are not files. GNU
		// longname/longlink records need no case of their own: archive/tar's
		// reader consumes them itself and applies them to the header that
		// follows, so they never reach Next.
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		}
		index.Files = append(index.Files, TarIndexEntry{
			Path:      hdr.Name,
			Size:      hdr.Size,
			Mode:      fmt.Sprintf("%04o", hdr.Mode&0o7777),
			ModTime:   hdr.ModTime.UTC().Format("2006-01-02T15:04:05Z"),
			IsDir:     hdr.Typeflag == tar.TypeDir,
			IsSymlink: hdr.Typeflag == tar.TypeSymlink,
		})
	}

	out, err := os.Create(archivePath + IndexSuffix) // #nosec G304 — derived from engine-controlled archivePath
	if err != nil {
		return fmt.Errorf("creating index sidecar: %w", err)
	}
	defer out.Close()

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(&index); err != nil {
		return fmt.Errorf("encoding index sidecar: %w", err)
	}
	return nil
}

// ReadTarIndex parses a tar-index JSON file produced by WriteTarIndex.
// Returns an error if the file is missing or the schema version is unknown.
func ReadTarIndex(r io.Reader) (TarIndex, error) {
	return readTarIndexLimited(r, bounded.IndexBytes)
}

func readTarIndexLimited(r io.Reader, limit int64) (TarIndex, error) {
	var idx TarIndex
	if err := bounded.DecodeJSON(r, limit, &idx); err != nil {
		return idx, fmt.Errorf("decoding tar index: %w", err)
	}
	if idx.Version != tarIndexVersion {
		return idx, fmt.Errorf("unsupported tar index version %d (expected %d)", idx.Version, tarIndexVersion)
	}
	return idx, nil
}

func baseName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[i+1:]
		}
	}
	return p
}
