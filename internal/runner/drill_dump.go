package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// The Runner's side of Docker Restore Drills (#794): reading a container
// Restore Point's Database Dump record and restoring just the dump into the
// drill's staging. Both only read from the Destination.

// errDrillDumpMissing: the point holds no dump artefact for the item.
var errDrillDumpMissing = errors.New("the Restore Point holds no Database Dump for this item")

// drillDumpRecord returns what rp recorded about a container item's dump, or
// nil when it holds none.
func (r *Runner) drillDumpRecord(ctx context.Context, rp db.RestorePoint, itemName string) (*drill.DumpRecord, error) {
	src, err := r.openDrillDump(ctx, rp, itemName)
	if err != nil {
		if errors.Is(err, errDrillDumpMissing) {
			return nil, nil
		}
		return nil, err
	}
	defer src.close()
	rec := &drill.DumpRecord{Kind: string(src.info.Meta.Kind), Bytes: src.info.StoredBytes, Oplog: src.info.Meta.Oplog, Image: src.info.Image}
	if src.info.HasMeta {
		rec.Bytes = src.info.Meta.UncompressedBytes
	}
	return rec, nil
}

// ExtractDumpForDrill restores the Database Dump of a container item of rp,
// uncompressed, into a new file in dir. It reads from the Destination only,
// under the hold HoldDestinationForDrill took (or its own).
func (r *Runner) ExtractDumpForDrill(ctx context.Context, rp db.RestorePoint, itemName, dir string) (string, error) {
	src, err := r.openDrillDump(ctx, rp, itemName)
	if err != nil {
		return "", err
	}
	defer src.close()
	if !src.info.HasMeta {
		return "", errors.New("the Database Dump has no metadata, so its engine is unknown")
	}
	return src.write(ctx, dir)
}

// drillDumpSource is one point's dump, open for reading.
type drillDumpSource struct {
	info  DrillDumpInfo
	write func(ctx context.Context, dir string) (string, error)
	close func()
}

// DrillDumpInfo aliases the engine's record so the runner's callers read one
// type.
type DrillDumpInfo = engine.DrillDumpInfo

func (r *Runner) openDrillDump(ctx context.Context, rp db.RestorePoint, itemName string) (drillDumpSource, error) {
	if err := ctx.Err(); err != nil {
		return drillDumpSource{}, err
	}
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("getting job: %w", err)
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("getting destination: %w", err)
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("adapter: %w", err)
	}
	if mID, isDedup := resolveManifestID(rp, itemName); isDedup {
		src, err := r.openDedupDrillDump(withReadOnlyDestination(ctx), adapter, dest, mID)
		if err != nil {
			storage.CloseAdapter(adapter)
		}
		return src, err
	}
	src, err := r.openClassicDrillDump(adapter, rp, itemName)
	if err != nil {
		storage.CloseAdapter(adapter)
	}
	return src, err
}

func (r *Runner) openDedupDrillDump(ctx context.Context, adapter storage.Adapter, dest db.StorageDestination, mID dedup.ID) (drillDumpSource, error) {
	repo, err := r.openExistingDedupRepoContext(ctx, adapter, dest)
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("open dedup repo: %w", err)
	}
	m, err := repo.GetManifest(mID)
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("reading the item's manifest: %w", err)
	}
	info, ok, err := engine.DrillDumpFromManifest(repo, m)
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("reading the Database Dump record: %w", err)
	}
	if !ok {
		return drillDumpSource{}, errDrillDumpMissing
	}
	return drillDumpSource{
		info: info,
		write: func(ctx context.Context, dir string) (string, error) {
			return engine.WriteDrillDumpFromManifest(ctx, repo, m, info.Meta.Kind, dir)
		},
		close: func() { storage.CloseAdapter(adapter) },
	}, nil
}

func (r *Runner) openClassicDrillDump(adapter storage.Adapter, rp db.RestorePoint, itemName string) (drillDumpSource, error) {
	if err := checkRestorePointImageFormatSupported(rp, itemName); err != nil {
		return drillDumpSource{}, err
	}
	entries, err := adapter.List(path.Join(rp.StoragePath, itemName))
	if errors.Is(err, fs.ErrNotExist) {
		// No directory for the item: it holds no dump either.
		return drillDumpSource{}, errDrillDumpMissing
	}
	if err != nil {
		return drillDumpSource{}, fmt.Errorf("listing the item's files: %w", err)
	}
	byName := map[string]storage.FileInfo{}
	var dumps []string
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		base := path.Base(e.Path)
		byName[base] = e
		if engine.ClassicDrillDumpFile(base) {
			dumps = append(dumps, base)
		}
	}
	if len(dumps) == 0 {
		return drillDumpSource{}, errDrillDumpMissing
	}
	if len(dumps) > 1 {
		sort.Strings(dumps)
		return drillDumpSource{}, fmt.Errorf("the item holds %d Database Dump files (%s); a drill cannot tell which one is current", len(dumps), strings.Join(dumps, ", "))
	}
	pass := r.ResolvePassphrase()
	read := func(name string, limit int64) ([]byte, error) {
		f, ok := byName[name]
		if !ok {
			if f, ok = byName[name+".age"]; !ok {
				return nil, nil
			}
		}
		rc, err := openDrillSidecar(adapter, f.Path, pass)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		defer rc.Close()
		return bounded.ReadAll(rc, limit)
	}
	var info DrillDumpInfo
	dump := byName[dumps[0]]
	info.StoredBytes = dump.Size
	metaJSON, err := read(engine.DatabaseDumpMetaFile, 64<<10)
	if err != nil {
		return drillDumpSource{}, err
	}
	if metaJSON != nil {
		if info.Meta, err = engine.ParseDatabaseDumpMeta(metaJSON); err != nil {
			return drillDumpSource{}, err
		}
		info.HasMeta = true
	}
	config, err := read("config.json", 4<<20)
	if err != nil {
		return drillDumpSource{}, err
	}
	isDigestOnly := rp.ItemImageFormats()[itemName] == db.ImageFormatDigest
	var imageMeta []byte
	if !isDigestOnly {
		imageMeta, _ = read("image_meta.json", 1<<20)
	}
	if isDigestOnly || len(imageMeta) == 0 {
		refMeta, imgRefErr := loadClassicDrillImageRefMeta(adapter, rp, itemName, byName, pass, isDigestOnly)
		if imgRefErr != nil {
			return drillDumpSource{}, imgRefErr
		}
		if refMeta != nil {
			imageMeta = refMeta
		}
	}
	info.Image = engine.DrillImageFromRecords(config, imageMeta)
	return drillDumpSource{
		info: info,
		write: func(ctx context.Context, dir string) (string, error) {
			rc, err := openDrillSidecar(adapter, dump.Path, pass)
			if err != nil {
				return "", fmt.Errorf("reading the Database Dump: %w", err)
			}
			defer rc.Close()
			return engine.WriteDrillDump(ctx, io.Reader(rc), info.Meta.Kind, dir, info.Meta.UncompressedBytes)
		},
		close: func() { storage.CloseAdapter(adapter) },
	}, nil
}

// loadClassicDrillImageRefMeta loads and verifies image_ref.json (or
// image_ref.json.age) for a classic Database Dump Restore Drill (#665). When
// isDigestOnly is true, presence, recorded checksum (when checksums exist),
// descriptor validity, and recorded item_image_digests match are all mandatory.
func loadClassicDrillImageRefMeta(adapter storage.Adapter, rp db.RestorePoint, itemName string, byName map[string]storage.FileInfo, pass string, isDigestOnly bool) ([]byte, error) {
	plainFile, hasPlain := byName[engine.ContainerImageRefFile]
	ageFile, hasAge := byName[engine.ContainerImageRefFile+".age"]
	if hasPlain && hasAge {
		return nil, fmt.Errorf("ambiguous %s for container %q (both plaintext and encrypted present)", engine.ContainerImageRefFile, itemName)
	}
	var (
		storedName string
		fileInfo   storage.FileInfo
	)
	switch {
	case hasPlain:
		storedName, fileInfo = engine.ContainerImageRefFile, plainFile
	case hasAge:
		storedName, fileInfo = engine.ContainerImageRefFile+".age", ageFile
	default:
		if isDigestOnly {
			return nil, fmt.Errorf("missing required %s for digest-only container %q", engine.ContainerImageRefFile, itemName)
		}
		return nil, nil
	}

	rc, err := adapter.Read(fileInfo.Path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", storedName, err)
	}
	rawStored, readErr := io.ReadAll(io.LimitReader(rc, maxEncryptedImageRefBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("reading %s: %w", storedName, readErr)
	}
	if len(rawStored) == 0 {
		return nil, fmt.Errorf("%s is empty", storedName)
	}
	if len(rawStored) > maxEncryptedImageRefBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", storedName, maxEncryptedImageRefBytes)
	}

	if expected := parseItemChecksums(rp.Metadata, itemName); len(expected) > 0 {
		wantHash, ok := expected[storedName]
		if !ok {
			return nil, fmt.Errorf("missing recorded checksum for %s", storedName)
		}
		sum := sha256.Sum256(rawStored)
		if actual := hex.EncodeToString(sum[:]); actual != wantHash {
			return nil, fmt.Errorf("%s checksum mismatch", storedName)
		}
	}

	ref, err := parseStoredImageRefBytes(storedName, rawStored, pass)
	if err != nil {
		return nil, err
	}

	if isDigestOnly {
		recordedDigest := rp.ItemImageDigests()[itemName]
		if recordedDigest == "" {
			return nil, fmt.Errorf("missing recorded image digest metadata for digest-only container %q", itemName)
		}
		canonicalRecorded, err := engine.ParseCanonicalSHA256Digest(recordedDigest)
		if err != nil {
			return nil, fmt.Errorf("invalid recorded image digest metadata for %q: %w", itemName, err)
		}
		if ref.Digest != canonicalRecorded {
			return nil, fmt.Errorf("%s digest %q does not match recorded digest %q", engine.ContainerImageRefFile, ref.Digest, canonicalRecorded)
		}
	}

	imageMeta, err := json.Marshal(struct {
		ImageTag    string   `json:"image_tag"`
		RepoDigests []string `json:"repo_digests"`
	}{
		ImageTag:    ref.Image,
		RepoDigests: []string{ref.Digest},
	})
	if err != nil {
		return nil, fmt.Errorf("encoding drill image metadata: %w", err)
	}
	return imageMeta, nil
}
