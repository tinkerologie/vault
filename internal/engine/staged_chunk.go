package engine

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/dedup"
)

// StagedChunkOptions controls how ChunkStagedItem converts a classic capture
// into a native dedup.Manifest.
type StagedChunkOptions struct {
	// Incremental indicates that the staged classic capture was taken with
	// changed_since filtering (omitting unchanged files from tar archives).
	// When true, every tar archive must carry a readable effective listing
	// sidecar (.listing.json) so unchanged files are carried forward from
	// parent instead of silently disappearing.
	Incremental bool
	// VolumeLinks is the capture's BackupResult.VolumeLinks.
	VolumeLinks map[string]UnchangedVolume
}

// ChunkStagedItem streams a frozen classic capture in stageDir into repo with
// file-level content-defined chunking and writes a native dedup.Manifest that
// is identical in layout to what BackupChunked produces directly.
//
// Used by multi-Destination fan-out (#803 / ADR 0014): workloads (and their
// containers) are captured ONCE to stageDir, restarted immediately, and then
// fanned out to any mix of Classic and Deduplicated Destinations without
// re-stopping containers or re-reading live filesystems.
//
// When parent is non-nil and the staged archive carries an effective listing
// sidecar (.listing.json), unchanged files omitted from an incremental archive
// are carried forward from parent while deleted files are dropped. When
// opts.Incremental is true (or item.Settings["changed_since"] is non-empty),
// a missing or unreadable .listing.json sidecar fails explicitly rather than
// committing an incomplete manifest.
func ChunkStagedItem(
	ctx context.Context,
	item BackupItem,
	stageDir string,
	repo *dedup.Repo,
	parent *dedup.Manifest,
	opts StagedChunkOptions,
	progress ProgressFunc,
) (dedup.ID, error) {
	if repo == nil {
		return dedup.ID{}, errors.New("staged chunk: dedup repo is nil")
	}
	changedSince, _ := item.Settings["changed_since"].(string)
	incremental := opts.Incremental || changedSince != ""
	if incremental && parent == nil {
		return dedup.ID{}, fmt.Errorf("staged chunk: incremental item %q requires a parent manifest", item.Name)
	}
	root, err := os.OpenRoot(stageDir)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged chunk: open staging dir: %w", err)
	}
	defer root.Close()

	switch item.Type {
	case "folder":
		return chunkStagedFolder(ctx, root, item, repo, parent, incremental, progress)
	case "plugin":
		return chunkStagedPlugin(ctx, root, item, repo, parent, incremental, progress)
	case "container":
		return chunkStagedContainer(ctx, root, item, repo, parent, incremental, opts.VolumeLinks, progress)
	default:
		return dedup.ID{}, fmt.Errorf("staged chunk: unsupported chunked item type %q", item.Type)
	}
}

// SupportsStagedChunking reports whether itemType produces a chunked dedup
// manifest via ChunkStagedItem (the same types that implement ChunkedHandler).
func SupportsStagedChunking(itemType string) bool {
	return itemType == "folder" || itemType == "plugin" || itemType == "container"
}

func chunkStagedFolder(
	ctx context.Context,
	root *os.Root,
	item BackupItem,
	repo *dedup.Repo,
	parent *dedup.Manifest,
	incremental bool,
	progress ProgressFunc,
) (dedup.ID, error) {
	archiveName, err := findRootArchive(root, "data.tar")
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged folder %q: %w", item.Name, err)
	}
	m, totalBytes, err := buildManifestFromStagedTar(ctx, root, archiveName, item.Name, repo, parent, incremental, progress)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged folder %q: %w", item.Name, err)
	}
	if data, metaErr := readRootBounded(root, "folder_meta.json", bounded.ManifestBytes); metaErr == nil {
		m.Root = decodeFolderMeta(data).Root
	}
	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged folder %q: write manifest: %w", item.Name, err)
	}
	if progress != nil {
		progress(item.Name, 100, fmt.Sprintf("manifest written (%d entries, %s)", len(m.Files), humanizeBytes(float64(totalBytes))))
	}
	return manifestID, nil
}

func chunkStagedPlugin(
	ctx context.Context,
	root *os.Root,
	item BackupItem,
	repo *dedup.Repo,
	parent *dedup.Manifest,
	incremental bool,
	progress ProgressFunc,
) (dedup.ID, error) {
	pluginName, _ := item.Settings["id"].(string)
	if pluginName == "" {
		pluginName = item.Name
	}
	safeName, err := normalizeRestoreComponent(pluginName)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged plugin %q: invalid plugin name: %w", item.Name, err)
	}

	m := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    item.Name,
		Files:   map[string]dedup.ManifestEntry{},
	}
	if archiveName, aErr := findRootArchive(root, "config.tar"); aErr == nil {
		m, _, err = buildManifestFromStagedTar(ctx, root, archiveName, item.Name, repo, parent, incremental, progress)
		if err != nil {
			return dedup.ID{}, fmt.Errorf("staged plugin %q: %w", item.Name, err)
		}
	}

	plgData, err := readRootBounded(root, safeName+".plg", bounded.ManifestBytes)
	if err == nil {
		chunkID, pErr := repo.Put(plgData)
		if pErr != nil {
			return dedup.ID{}, fmt.Errorf("staged plugin %q: store .plg: %w", item.Name, pErr)
		}
		m.Installer = &dedup.ManifestEntry{Size: int64(len(plgData)), Chunks: []dedup.ID{chunkID}}
	} else if !errors.Is(err, os.ErrNotExist) {
		return dedup.ID{}, fmt.Errorf("staged plugin %q: read .plg: %w", item.Name, err)
	}

	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged plugin %q: write manifest: %w", item.Name, err)
	}
	if progress != nil {
		progress(item.Name, 100, fmt.Sprintf("manifest written (%d entries)", len(m.Files)))
	}
	return manifestID, nil
}

func chunkStagedContainer(
	ctx context.Context,
	root *os.Root,
	item BackupItem,
	repo *dedup.Repo,
	parent *dedup.Manifest,
	incremental bool,
	unchanged map[string]UnchangedVolume,
	progress ProgressFunc,
) (dedup.ID, error) {
	m := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    item.Name,
		Files:   map[string]dedup.ManifestEntry{},
	}

	// 1. Container inspect JSON (config.json -> __inspect).
	inspectBody, err := readRootBounded(root, "config.json", bounded.ManifestBytes)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged container %q: read config.json: %w", item.Name, err)
	}
	inspectChunkID, err := repo.Put(inspectBody)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged container %q: put inspect: %w", item.Name, err)
	}
	m.Files[containerInspectKey] = dedup.ManifestEntry{
		Size:   int64(len(inspectBody)),
		Chunks: []dedup.ID{inspectChunkID},
	}

	// 2. Optional image_meta.json -> __image_meta. When classic digest-only
	// capture omitted image.tar/image_meta.json and wrote image_ref.json,
	// synthesize __image_meta from image_ref.json so Deduplicated Destinations
	// attached to the same Job still receive the pinned digest (ADR 0014 +
	// ADR 0018). Otherwise fall back to parent carry-forward on incremental
	// captures when classic backup skipped saving the unchanged image.
	var imageMetaBody []byte
	if metaBody, rErr := readRootBounded(root, "image_meta.json", bounded.ManifestBytes); rErr == nil {
		metaChunkID, pErr := repo.Put(metaBody)
		if pErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: put image_meta: %w", item.Name, pErr)
		}
		imageMetaBody = metaBody
		m.Files[containerImageMetaKey] = dedup.ManifestEntry{
			Size:   int64(len(metaBody)),
			Chunks: []dedup.ID{metaChunkID},
		}
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return dedup.ID{}, fmt.Errorf("staged container %q: read image_meta.json: %w", item.Name, rErr)
	} else if refBody, imageRefErr := readRootBounded(root, ContainerImageRefFile, MaxContainerImageRefBytes); imageRefErr == nil {
		ref, pErr := ParseContainerImageRef(refBody)
		if pErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: parse %s: %w", item.Name, ContainerImageRefFile, pErr)
		}
		synth, mErr := json.Marshal(imageMeta{
			ImageTag:    ref.Image,
			RepoDigests: []string{ref.Digest},
		})
		if mErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: marshal synthesized image_meta: %w", item.Name, mErr)
		}
		metaChunkID, putErr := repo.Put(synth)
		if putErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: put synthesized image_meta: %w", item.Name, putErr)
		}
		imageMetaBody = synth
		m.Files[containerImageMetaKey] = dedup.ManifestEntry{
			Size:   int64(len(synth)),
			Chunks: []dedup.ID{metaChunkID},
		}
	} else if !errors.Is(imageRefErr, os.ErrNotExist) {
		return dedup.ID{}, fmt.Errorf("staged container %q: read %s: %w", item.Name, ContainerImageRefFile, imageRefErr)
	} else if parent != nil {
		if prevMeta, hasPrev := parent.Files[containerImageMetaKey]; hasPrev && len(prevMeta.Chunks) > 0 {
			m.Files[containerImageMetaKey] = prevMeta
			if imageMetaBody, err = repo.Get(prevMeta.Chunks[0]); err != nil {
				return dedup.ID{}, fmt.Errorf("staged container %q: read image_meta of the previous backup: %w", item.Name, err)
			}
		}
	}

	if err := chunkStagedImage(ctx, root, item.Name, inspectBody, imageMetaBody, repo, parent, &m); err != nil {
		return dedup.ID{}, err
	}

	// 3. Optional Unraid template XML (template.xml -> __template), falling back
	// to parent carry-forward on incremental captures when template was unchanged.
	if tmplEntry, ok, tErr := chunkRootSmallFile(root, containerTemplateFile, repo); tErr != nil {
		return dedup.ID{}, fmt.Errorf("staged container %q: put template: %w", item.Name, tErr)
	} else if ok {
		m.Files[containerTemplateKey] = tmplEntry
	} else if parent != nil {
		if prevTmpl, hasPrev := parent.Files[containerTemplateKey]; hasPrev {
			m.Files[containerTemplateKey] = prevTmpl
		}
	}

	// 4. Optional Database Dump (database.sql, database.archive, or database.rdb
	// [.gz|.zst] -> __dbdump__, database.replay -> __dbdump_replay__) and
	// companion metadata (database.meta.json -> __dbdump_meta__, also written
	// standalone by SQLite Online Backup).
	if dumpName, dErr := findRootDatabaseDump(root); dErr == nil {
		dumpEntry, cErr := chunkDecompressedRootFile(ctx, root, dumpName, repo)
		if cErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: chunk database dump: %w", item.Name, cErr)
		}
		m.Files[ContainerDBDumpKey] = dumpEntry
		if _, rErr := root.Stat(DatabaseReplayMarker); rErr == nil {
			m.Files[ContainerDBReplayKey] = dedup.ManifestEntry{}
		}
	}
	if metaEntry, ok, mErr := chunkRootSmallFile(root, DatabaseDumpMetaFile, repo); mErr != nil {
		return dedup.ID{}, fmt.Errorf("staged container %q: put database dump meta: %w", item.Name, mErr)
	} else if ok {
		m.Files[ContainerDBDumpMetaKey] = metaEntry
	}

	// 5. Volumes from volumes.json.
	var vols []VolumeManifestEntry
	if vf, vErr := root.Open("volumes.json"); vErr == nil {
		jErr := bounded.DecodeJSON(vf, bounded.ManifestBytes, &vols)
		_ = vf.Close()
		if jErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: parse volumes.json: %w", item.Name, jErr)
		}
	} else if !errors.Is(vErr, os.ErrNotExist) {
		return dedup.ID{}, fmt.Errorf("staged container %q: read volumes.json: %w", item.Name, vErr)
	}

	for _, vol := range vols {
		if err := ctx.Err(); err != nil {
			return dedup.ID{}, err
		}
		key := containerVolPrefix + vol.Destination
		if !vol.BackedUp {
			// When an incremental capture skipped an unchanged volume, carry
			// forward the parent's volume sub-manifest if one exists.
			if vol.SkipReason == SkipReasonUnchanged && parent != nil {
				if prev, ok := parent.Files[key]; ok && len(prev.Chunks) > 0 {
					if now, ok := unchanged[vol.Destination]; ok {
						id, lErr := carryVolume(repo, prev.Chunks[0], now)
						if lErr != nil {
							return dedup.ID{}, fmt.Errorf("staged container %q: carry forward volume %s: %w", item.Name, vol.Destination, lErr)
						}
						prev.Chunks = []dedup.ID{id}
						if root, ok := now.Files["."]; ok {
							prev = carriedEntry(prev, root)
						}
					}
					m.Files[key] = prev
					continue
				}
				if prevFile, ok := parent.Files[containerVolFilePrefix+vol.Destination]; ok && len(prevFile.Chunks) > 0 {
					if now, ok := unchanged[vol.Destination].Files["."]; ok {
						prevFile = carriedEntry(prevFile, now)
					}
					m.Files[containerVolFilePrefix+vol.Destination] = prevFile
					continue
				}
			}
			m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
			continue
		}
		if !safeVolumeArchiveName(vol.Archive) {
			return dedup.ID{}, fmt.Errorf("staged container %q: unsafe volume archive name %q", item.Name, vol.Archive)
		}
		if vol.IsFile {
			entry, fErr := chunkSingleFileFromStagedTar(ctx, root, vol.Archive, repo)
			if fErr != nil {
				return dedup.ID{}, fmt.Errorf("staged container %q: chunk file mount %s: %w", item.Name, vol.Destination, fErr)
			}
			m.Files[containerVolFilePrefix+vol.Destination] = entry
			continue
		}

		var volParent *dedup.Manifest
		if parent != nil {
			if prev, ok := parent.Files[key]; ok && len(prev.Chunks) > 0 {
				sub, gErr := repo.GetManifest(prev.Chunks[0])
				if gErr != nil {
					if incremental {
						return dedup.ID{}, fmt.Errorf("staged container %q: load parent volume %s manifest: %w", item.Name, vol.Destination, gErr)
					}
				} else {
					volParent = &sub
				}
			}
		}
		volManifest, _, vErr := buildManifestFromStagedTar(ctx, root, vol.Archive, vol.Destination, repo, volParent, incremental, progress)
		if vErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: chunk volume %s: %w", item.Name, vol.Destination, vErr)
		}
		volManifestID, pErr := repo.PutManifest(vol.Destination, volManifest)
		if pErr != nil {
			return dedup.ID{}, fmt.Errorf("staged container %q: write volume %s manifest: %w", item.Name, vol.Destination, pErr)
		}
		m.Files[key] = volumePointerEntryFromManifest(vol, volManifestID)
	}

	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("staged container %q: write manifest: %w", item.Name, err)
	}
	if progress != nil {
		progress(item.Name, 100, fmt.Sprintf("manifest written (%d entries)", len(m.Files)))
	}
	return manifestID, nil
}

// volumeLinkCollector notes the links, modes and owners of the volumes that a
// classic container capture leaves out as unchanged, keyed by their path in the
// container. No archive holds them, the parent manifest of a Deduplicated
// Destination may predate the link record, and a chmod or chown does not count
// as a change. It reads them in the walk that decides whether a
// volume changed, so that no volume is walked again while its container is
// stopped. A nil collector notes nothing.
type volumeLinkCollector struct {
	exclusions []string
	links      map[string]UnchangedVolume
}

func newVolumeLinkCollector(item BackupItem, exclusions []string) *volumeLinkCollector {
	if wanted, _ := item.Settings[SettingUnchangedVolumeLinks].(bool); !wanted {
		return nil
	}
	return &volumeLinkCollector{exclusions: exclusions, links: map[string]UnchangedVolume{}}
}

// pathChanged is pathChangedSinceWithPrev for the volume at destination, whose
// files are at source. Links follow the rules of the archive walk: they are not
// followed, and an excluded or unreadable one is left out.
func (c *volumeLinkCollector) pathChanged(ctx context.Context, destination, source string, changedSince time.Time, prevPaths map[string]struct{}) (bool, error) {
	if c == nil {
		return pathChangedSinceWithPrev(ctx, source, changedSince, prevPaths)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		// A file mount has no links. The walk reports anything else.
		changed, err := pathChangedSinceWithPrev(ctx, source, changedSince, prevPaths)
		if info, statErr := os.Lstat(source); err == nil && !changed && statErr == nil {
			c.links[destination] = UnchangedVolume{Files: map[string]dedup.ManifestEntry{".": modeAndOwner(info)}}
		}
		return changed, err
	}
	defer root.Close()
	exclusions := mapExclusionsToVolume(c.exclusions, destination)
	links, files := map[string]dedup.ManifestLink{}, map[string]dedup.ManifestEntry{}
	if info, err := root.Stat("."); err == nil {
		files["."] = modeAndOwner(info)
	}
	changed, err := walkChangedSince(ctx, source, changedSince, prevPaths, func(rel string, info os.FileInfo) {
		if info.Mode()&os.ModeSymlink == 0 {
			files[filepath.ToSlash(rel)] = modeAndOwner(info)
			return
		}
		for p := rel; p != "."; p = filepath.Dir(p) {
			if shouldExcludePath(p, exclusions) {
				return
			}
		}
		target, err := readSourceLink(root, rel)
		if err != nil {
			log.Printf("engine: skipping unreadable symlink %s: %v", rel, err)
			return
		}
		uid, gid := fileOwner(info)
		links[filepath.ToSlash(rel)] = newManifestLink(target, info.ModTime(), uid, gid)
	})
	if err == nil && !changed {
		c.links[destination] = UnchangedVolume{Links: links, Files: files}
	}
	return changed, err
}

func modeAndOwner(info os.FileInfo) dedup.ManifestEntry {
	entry := dedup.ManifestEntry{Mode: recordedMode(info), IsDir: info.IsDir()}
	setManifestOwner(&entry, info)
	return entry
}

// record adds what the walk noted of the unchanged volume at destination to result.
func (c *volumeLinkCollector) record(result *BackupResult, destination string) {
	if c == nil {
		return
	}
	now, ok := c.links[destination]
	if !ok {
		return
	}
	if result.VolumeLinks == nil {
		result.VolumeLinks = map[string]UnchangedVolume{}
	}
	result.VolumeLinks[destination] = now
}

// carryVolume returns the sub-manifest for an unchanged volume: the parent's own
// when nothing differs, else one with the contents of the parent's files and the
// links, modes and owners of this run.
func carryVolume(repo *dedup.Repo, parentID dedup.ID, now UnchangedVolume) (dedup.ID, error) {
	sub, err := repo.GetManifest(parentID)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("load parent manifest: %w", err)
	}
	same := maps.EqualFunc(sub.Links, now.Links, sameManifestLink)
	for rel, prev := range sub.Files {
		entry, ok := now.Files[rel]
		if !ok || entry.IsDir != prev.IsDir {
			continue
		}
		carried := carriedEntry(prev, entry)
		uid, gid := prev.Owner()
		if newUID, newGID := carried.Owner(); carried.Mode != prev.Mode || newUID != uid || newGID != gid {
			sub.Files[rel] = carried
			same = false
		}
	}
	if same {
		return parentID, nil
	}
	sub.Links = now.Links
	maps.DeleteFunc(sub.Files, func(rel string, _ dedup.ManifestEntry) bool { return atOrBelowLink(now.Links, rel) })
	id, err := repo.PutManifest(sub.Item, sub)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("write manifest: %w", err)
	}
	return id, nil
}

// sameManifestLink ignores the modification time, which a restore does not use
// and which an archive rounds differently from a walk.
func sameManifestLink(a, b dedup.ManifestLink) bool {
	uid, gid := a.Owner()
	otherUID, otherGID := b.Owner()
	return a.Target == b.Target && uid == otherUID && gid == otherGID
}

// buildManifestFromStagedTar reads a staged tar (plain, gzip, or zstd) from
// root and chunks every regular file entry into repo using file-level CDC.
// Symbolic links are recorded in Manifest.Links as the direct walk does. An
// incremental archive holds every link whatever its age, so none are carried
// forward from parent.
func buildManifestFromStagedTar(
	ctx context.Context,
	root *os.Root,
	archiveName string,
	itemLabel string,
	repo *dedup.Repo,
	parent *dedup.Manifest,
	incremental bool,
	progress ProgressFunc,
) (dedup.Manifest, int64, error) {
	m := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    itemLabel,
		Files:   map[string]dedup.ManifestEntry{},
	}

	chunker, err := dedup.NewChunker(repo.SplitterSecret())
	if err != nil {
		return dedup.Manifest{}, 0, fmt.Errorf("init chunker: %w", err)
	}

	f, err := root.Open(archiveName)
	if err != nil {
		return dedup.Manifest{}, 0, fmt.Errorf("open archive %s: %w", archiveName, err)
	}
	defer f.Close()

	dr, closeDecomp, err := DecompressingReader(f)
	if err != nil {
		return dedup.Manifest{}, 0, fmt.Errorf("open decompressor for %s: %w", archiveName, err)
	}
	defer func() { _ = closeDecomp() }()

	// Load effective listing sidecar when present (used both to propagate
	// SQLiteSnapshot flags onto freshly chunked files and to carry forward
	// unchanged files from parent on incremental captures).
	listing, hasListing, listErr := readRootListing(root, archiveName+ListingSuffix)
	if incremental {
		if listErr != nil {
			return dedup.Manifest{}, 0, fmt.Errorf("read incremental listing %s: %w", archiveName+ListingSuffix, listErr)
		}
		if !hasListing {
			return dedup.Manifest{}, 0, fmt.Errorf("incremental archive %s is missing required listing sidecar %s", archiveName, archiveName+ListingSuffix)
		}
	}
	var snapshotPaths map[string]bool
	if hasListing {
		for _, le := range listing.Files {
			if !le.SQLiteSnapshot {
				continue
			}
			if rel := cleanStagedTarRel(le.Path); rel != "" && rel != "." {
				if snapshotPaths == nil {
					snapshotPaths = make(map[string]bool)
				}
				snapshotPaths[rel] = true
			}
		}
	}

	tr := NewTarReader(dr)
	var totalBytes int64
	for {
		if err := ctx.Err(); err != nil {
			return dedup.Manifest{}, 0, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return dedup.Manifest{}, 0, fmt.Errorf("read tar header in %s: %w", archiveName, err)
		}

		rel := cleanStagedTarRel(hdr.Name)
		if rel == "" || rel == "." {
			continue
		}

		mode := recordedMode(hdr.FileInfo())
		modTime := hdr.ModTime.UTC().Format(time.RFC3339)
		uid, gid := hdr.Uid, hdr.Gid
		var uidPtr, gidPtr *int
		if uid >= 0 && gid >= 0 {
			u, g := uid, gid
			uidPtr, gidPtr = &u, &g
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			m.Files[rel] = dedup.ManifestEntry{
				Mode:    mode,
				ModTime: modTime,
				IsDir:   true,
				UID:     uidPtr,
				GID:     gidPtr,
			}
		case tar.TypeReg:
			chunks, written, cErr := chunkStreamIntoRepo(ctx, chunker, repo, tr)
			if cErr != nil {
				return dedup.Manifest{}, 0, fmt.Errorf("chunk %s: %w", rel, cErr)
			}
			totalBytes += written
			m.Files[rel] = dedup.ManifestEntry{
				Size:           written,
				Mode:           mode,
				ModTime:        modTime,
				Chunks:         chunks,
				UID:            uidPtr,
				GID:            gidPtr,
				SQLiteSnapshot: snapshotPaths[rel],
			}
			if progress != nil {
				progress(itemLabel, -1, "chunked "+rel)
			}
		case tar.TypeSymlink:
			if m.Links == nil {
				m.Links = map[string]dedup.ManifestLink{}
			}
			m.Links[rel] = newManifestLink(hdr.Linkname, hdr.ModTime, uid, gid)
		}
	}

	// Carry forward unchanged files from parent when this archive was an
	// incremental capture with an authoritative effective listing sidecar.
	if parent != nil && hasListing {
		for _, le := range listing.Files {
			rel := cleanStagedTarRel(le.Path)
			if rel == "" || rel == "." {
				continue
			}
			if _, already := m.Files[rel]; already || atOrBelowLink(m.Links, rel) {
				continue
			}
			if prev, hasPrev := parent.Files[rel]; hasPrev && prev.IsDir == le.IsDir {
				m.Files[rel] = carriedEntry(prev, listedModeAndOwner(le, prev))
				totalBytes += prev.Size
			}
		}
	}

	return m, totalBytes, nil
}

// listedModeAndOwner is the mode and owner that a listing gives for a file. A
// mode that cannot be read stays the parent's.
func listedModeAndOwner(le TarIndexEntry, parent dedup.ManifestEntry) dedup.ManifestEntry {
	entry := dedup.ManifestEntry{Mode: parent.Mode, UID: le.UID, GID: le.GID}
	if mode, err := strconv.ParseUint(le.Mode, 8, 12); err == nil {
		entry.Mode = uint32(mode)
	}
	return entry
}

// atOrBelowLink reports whether the clean relative path rel is one of links or
// lies below one. The parent's entry for such a path describes a file or
// directory that a link has replaced since.
func atOrBelowLink(links map[string]dedup.ManifestLink, rel string) bool {
	if _, ok := links[rel]; ok {
		return true
	}
	_, below := dedup.LinkAbove(links, rel)
	return below
}

func chunkSingleFileFromStagedTar(ctx context.Context, root *os.Root, archiveName string, repo *dedup.Repo) (dedup.ManifestEntry, error) {
	chunker, err := dedup.NewChunker(repo.SplitterSecret())
	if err != nil {
		return dedup.ManifestEntry{}, fmt.Errorf("init chunker: %w", err)
	}
	f, err := root.Open(archiveName)
	if err != nil {
		return dedup.ManifestEntry{}, err
	}
	defer f.Close()

	dr, closeDecomp, err := DecompressingReader(f)
	if err != nil {
		return dedup.ManifestEntry{}, err
	}
	defer func() { _ = closeDecomp() }()

	tr := NewTarReader(dr)
	for {
		if err := ctx.Err(); err != nil {
			return dedup.ManifestEntry{}, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return dedup.ManifestEntry{}, fmt.Errorf("single-file archive %s has no regular file entry", archiveName)
		}
		if err != nil {
			return dedup.ManifestEntry{}, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		chunks, written, cErr := chunkStreamIntoRepo(ctx, chunker, repo, tr)
		if cErr != nil {
			return dedup.ManifestEntry{}, cErr
		}
		entry := dedup.ManifestEntry{
			Size:    written,
			Mode:    recordedMode(hdr.FileInfo()),
			ModTime: hdr.ModTime.UTC().Format(time.RFC3339),
			Chunks:  chunks,
		}
		if hdr.Uid >= 0 && hdr.Gid >= 0 {
			u, g := hdr.Uid, hdr.Gid
			entry.UID, entry.GID = &u, &g
		}
		return entry, nil
	}
}

func chunkStreamIntoRepo(ctx context.Context, chunker *dedup.Chunker, repo *dedup.Repo, r io.Reader) ([]dedup.ID, int64, error) {
	var chunks []dedup.ID
	var total int64
	if err := chunker.Split(r, func(chunk []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, err := repo.Put(chunk)
		if err != nil {
			return err
		}
		chunks = append(chunks, id)
		total += int64(len(chunk))
		return nil
	}); err != nil {
		return nil, 0, err
	}
	return chunks, total, nil
}

func chunkDecompressedRootFile(ctx context.Context, root *os.Root, name string, repo *dedup.Repo) (dedup.ManifestEntry, error) {
	chunker, err := dedup.NewChunker(repo.SplitterSecret())
	if err != nil {
		return dedup.ManifestEntry{}, fmt.Errorf("init chunker: %w", err)
	}
	f, err := root.Open(name)
	if err != nil {
		return dedup.ManifestEntry{}, err
	}
	defer f.Close()
	dr, closeDecomp, err := DecompressingReader(f)
	if err != nil {
		return dedup.ManifestEntry{}, err
	}
	defer func() { _ = closeDecomp() }()
	chunks, written, err := chunkStreamIntoRepo(ctx, chunker, repo, dr)
	if err != nil {
		return dedup.ManifestEntry{}, err
	}
	return dedup.ManifestEntry{Size: written, Chunks: chunks}, nil
}

func readRootBounded(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return bounded.ReadAll(f, limit)
}

func chunkRootSmallFile(root *os.Root, name string, repo *dedup.Repo) (dedup.ManifestEntry, bool, error) {
	data, err := readRootBounded(root, name, bounded.ManifestBytes)
	if errors.Is(err, os.ErrNotExist) {
		return dedup.ManifestEntry{}, false, nil
	}
	if err != nil {
		return dedup.ManifestEntry{}, false, err
	}
	id, err := repo.Put(data)
	if err != nil {
		return dedup.ManifestEntry{}, false, err
	}
	return dedup.ManifestEntry{Size: int64(len(data)), Chunks: []dedup.ID{id}}, true, nil
}

// volumePointerEntryFromManifest builds the synthetic __vol__<destination>
// manifest entry from the root directory metadata already captured in
// volumes.json while the container was stopped, avoiding a post-restart
// os.Stat race against vol.Source. Falls back to volumePointerEntry only for
// legacy captures where RootMode was not recorded (zero).
func volumePointerEntryFromManifest(vol VolumeManifestEntry, sub dedup.ID) dedup.ManifestEntry {
	if vol.RootMode != 0 {
		entry := dedup.ManifestEntry{
			Size:   0,
			Mode:   vol.RootMode & 0o7777,
			Chunks: []dedup.ID{sub},
		}
		if vol.RootUID >= 0 && vol.RootGID >= 0 {
			u, g := vol.RootUID, vol.RootGID
			entry.UID = &u
			entry.GID = &g
		}
		return entry
	}
	return volumePointerEntry(vol.Source, sub)
}

func findRootDatabaseDump(root *os.Root) (string, error) {
	for _, artifact := range databaseDumpArtifacts {
		if name, err := findRootArchive(root, artifact); err == nil {
			return name, nil
		}
	}
	return "", os.ErrNotExist
}

func findRootArchive(root *os.Root, base string) (string, error) {
	for _, ext := range []string{".zst", ".gz", ""} {
		name := base + ext
		if fi, err := root.Stat(name); err == nil && !fi.IsDir() {
			return name, nil
		}
	}
	return "", os.ErrNotExist
}

func readRootListing(root *os.Root, name string) (TarIndex, bool, error) {
	f, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return TarIndex{}, false, nil
	}
	if err != nil {
		return TarIndex{}, false, err
	}
	defer f.Close()
	idx, err := ReadTarIndex(f)
	if err != nil {
		return TarIndex{}, false, err
	}
	return idx, true, nil
}

func cleanStagedTarRel(name string) string {
	clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(name), "./"))
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}
