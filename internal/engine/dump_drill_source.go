package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/dedup"
)

// Reading a container Restore Point's Database Dump for a Restore Drill
// (#794). The drill fetches only the dump, its metadata and the recorded
// image, never the volumes or the image tarball.

// maxDrillRecordBytes bounds a recorded config or image metadata read for a
// drill.
const maxDrillRecordBytes = 4 << 20

// DrillDumpInfo is what a Restore Point records about a container's dump.
type DrillDumpInfo struct {
	Meta DatabaseDumpMeta
	// HasMeta is false for a dump written before its metadata existed.
	HasMeta bool
	// StoredBytes is the size the Destination holds: the dedup entry's
	// (uncompressed) size or the classic file's (compressed) size.
	StoredBytes int64
	Image       DrillImage
}

// DrillImageFromRecords reads the image a container ran from its recorded
// inspect JSON (Config.Image and the image ID) and image metadata (repo
// digests). Nothing else of the inspect, environment included, is kept.
func DrillImageFromRecords(inspectJSON, imageMetaJSON []byte) DrillImage {
	var img DrillImage
	var inspect struct {
		Image  string `json:"Image"`
		Config struct {
			Image string `json:"Image"`
		} `json:"Config"`
	}
	if json.Unmarshal(inspectJSON, &inspect) == nil {
		img.Ref, img.ID = inspect.Config.Image, inspect.Image
	}
	var meta imageMeta
	if len(imageMetaJSON) > 0 && json.Unmarshal(imageMetaJSON, &meta) == nil {
		img.RepoDigests = meta.RepoDigests
	}
	return img
}

// DrillDumpFromManifest reads a dedup container manifest's dump record.
// ok is false when the manifest holds no dump.
func DrillDumpFromManifest(repo ContainerRestoreRepository, m dedup.Manifest) (info DrillDumpInfo, ok bool, err error) {
	entry, found := m.Files[ContainerDBDumpKey]
	if !found || len(entry.Chunks) == 0 {
		return DrillDumpInfo{}, false, nil
	}
	info.StoredBytes = entry.Size
	if info.Meta, info.HasMeta, err = DatabaseDumpMetaFromManifest(repo, m); err != nil {
		return DrillDumpInfo{}, false, err
	}
	small := func(key string) ([]byte, error) {
		e, ok := m.Files[key]
		if !ok || len(e.Chunks) == 0 {
			return nil, nil
		}
		if e.Size > maxDrillRecordBytes || len(e.Chunks) > 1 {
			return nil, fmt.Errorf("%s is too large", key)
		}
		return repo.Get(e.Chunks[0])
	}
	inspect, err := small(containerInspectKey)
	if err != nil {
		return DrillDumpInfo{}, false, fmt.Errorf("reading the recorded container config: %w", err)
	}
	// Image metadata is best-effort at backup time, so it may be absent.
	meta, _ := small(containerImageMetaKey)
	info.Image = DrillImageFromRecords(inspect, meta)
	return info, true, nil
}

// WriteDrillDumpFromManifest writes a dedup container manifest's dump into
// a new file in dir, named after its engine's artefact, and returns its
// path. The size must match the manifest's.
func WriteDrillDumpFromManifest(ctx context.Context, repo ContainerRestoreRepository, m dedup.Manifest, kind DatabaseKind, dir string) (string, error) {
	entry, found := m.Files[ContainerDBDumpKey]
	if !found || len(entry.Chunks) == 0 {
		return "", errors.New("the Restore Point holds no Database Dump")
	}
	p := filepath.Join(dir, DatabaseDumpArtifact(kind))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a fixed name in the drill's own staging
	if err != nil {
		return "", fmt.Errorf("creating the drill's dump file: %w", err)
	}
	var written int64
	for _, id := range entry.Chunks {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return "", err
		}
		chunk, err := repo.Get(id)
		if err != nil {
			_ = f.Close()
			return "", fmt.Errorf("reading a chunk of the Database Dump: %w", err)
		}
		n, err := f.Write(chunk)
		written += int64(n)
		if err != nil {
			_ = f.Close()
			return "", fmt.Errorf("writing the drill's dump file: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("writing the drill's dump file: %w", err)
	}
	if written != entry.Size {
		return "", fmt.Errorf("the Database Dump's chunks hold %d bytes; the manifest records %d", written, entry.Size)
	}
	return p, nil
}

// ClassicDrillDumpFile reports whether a classic Restore Point file name
// (encrypted or not) is a Database Dump artefact.
func ClassicDrillDumpFile(name string) bool {
	return isDatabaseDumpFile(strings.TrimSuffix(name, ".age"))
}

// WriteDrillDump decompresses a classic dump artefact read from r into a new
// file in dir and returns its path. The result must be exactly want bytes,
// the uncompressed size database.meta.json recorded: a dump cut short at a
// statement boundary would otherwise replay cleanly and pass.
func WriteDrillDump(ctx context.Context, r io.Reader, kind DatabaseKind, dir string, want int64) (string, error) {
	if want <= 0 {
		return "", errors.New("the Database Dump's metadata records no size, so a short dump could not be told apart")
	}
	plain, closeReader, err := detectingReader(r)
	if err != nil {
		return "", fmt.Errorf("decompressing the Database Dump: %w", err)
	}
	defer func() { _ = closeReader() }()
	p := filepath.Join(dir, DatabaseDumpArtifact(kind))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a fixed name in the drill's own staging
	if err != nil {
		return "", fmt.Errorf("creating the drill's dump file: %w", err)
	}
	n, err := contextCopy(ctx, f, io.LimitReader(plain, want+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("writing the drill's dump file: %w", err)
	}
	switch {
	case n > want:
		return "", fmt.Errorf("the Database Dump is larger than the %d bytes its metadata records", want)
	case n < want:
		return "", fmt.Errorf("the Database Dump is %d bytes, %d short of the %d its metadata records", n, want-n, want)
	}
	return p, nil
}

// ParseDatabaseDumpMeta parses a database.meta.json body.
func ParseDatabaseDumpMeta(body []byte) (DatabaseDumpMeta, error) {
	return decodeDatabaseDumpMeta(bytes.NewReader(body))
}
