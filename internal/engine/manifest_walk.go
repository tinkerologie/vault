package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tinkerologie/vault/internal/dedup"
)

// WalkManifestClosure walks the dedup manifest graph rooted at the given
// top-level manifest IDs and returns every reachable chunk ID, partitioned
// into manifest chunks (the tops plus any nested container-volume
// sub-manifests) and leaf chunks (file data, installer payloads, and any
// segment chunks belonging to segmented manifests). The returned slices are
// de-duplicated.
//
// Why this exists: container manifests reference file data only *indirectly*.
// Each `__vol__<dest>` entry's single chunk is a sub-manifest ID (a
// FolderHandler.BackupChunked manifest) whose own entries list the real data
// chunks. A non-recursive walk over a container manifest therefore never sees
// the volume data, which silently breaks two things:
//
//   - GC reachability — RunGC marks the direct chunks of every "live" manifest.
//     If the live set holds only the top manifest, the volume data chunks are
//     unmarked and any pack that contains only such chunks is swept (data
//     loss). Expanding the live set with the sub-manifest IDs returned here
//     fixes it without changing the GC mark phase.
//   - Deep verify — must re-read and re-hash every chunk a restore would touch,
//     including the volume data one level down.
//
// Folder and plugin top-level manifests have no sub-manifests, so the walk just
// returns their data chunks. Sub-manifest detection is key-aware
// (containerVolPrefix) AND confirmed by a manifest decode, so a real file
// literally named like a `__vol__` key is treated as ordinary data rather than
// mis-recursed. A chunk under such a key that cannot be read at all is an error:
// it may be a sub-manifest, and treating it as data would hide everything it
// references from GC.
func WalkManifestClosure(repo *dedup.Repo, tops []dedup.ID) (manifests, data []dedup.ID, err error) {
	if repo == nil {
		return nil, nil, fmt.Errorf("WalkManifestClosure: nil repo")
	}
	seen := make(map[dedup.ID]struct{})

	var walkDecoded func(id dedup.ID, m dedup.Manifest, segments []dedup.ID) error
	walkDecoded = func(id dedup.ID, m dedup.Manifest, segments []dedup.ID) error {
		seen[id] = struct{}{}
		manifests = append(manifests, id)

		// Include any segment chunks of a segmented manifest in data (not
		// manifests, because callers like RunGC decode every entry in
		// manifests as a full manifest) so quick/deep verify covers them too.
		for _, segID := range segments {
			if _, ok := seen[segID]; ok {
				continue
			}
			seen[segID] = struct{}{}
			data = append(data, segID)
		}
		for key, entry := range m.Files {
			isVol := strings.HasPrefix(key, containerVolPrefix)
			for _, c := range entry.Chunks {
				if _, ok := seen[c]; ok {
					continue
				}
				// A __vol__ entry's chunk is expected to be a sub-manifest.
				// Confirm by decoding once before recursing so a pathological
				// data chunk under such a key can't derail the walk and large
				// segmented sub-manifests are not fetched and decoded twice.
				if isVol {
					subM, subSegments, derr := repo.GetManifestWithSegments(c)
					if derr == nil {
						if werr := walkDecoded(c, subM, subSegments); werr != nil {
							return werr
						}
						continue
					}
					if !errors.Is(derr, dedup.ErrNotManifest) {
						return fmt.Errorf("walk nested manifest %x under %q: %w", c[:8], key, derr)
					}
				}
				seen[c] = struct{}{}
				data = append(data, c)
			}
		}
		// Installer payload chunks live outside Files but are real data a
		// restore reads, so deep verify must re-hash them too.
		if m.Installer != nil {
			for _, c := range m.Installer.Chunks {
				if _, ok := seen[c]; ok {
					continue
				}
				seen[c] = struct{}{}
				data = append(data, c)
			}
		}
		return nil
	}

	walk := func(id dedup.ID) error {
		if _, ok := seen[id]; ok {
			return nil
		}
		m, segments, err := repo.GetManifestWithSegments(id)
		if err != nil {
			return fmt.Errorf("walk manifest %x: %w", id[:8], err)
		}
		return walkDecoded(id, m, segments)
	}

	for _, t := range tops {
		if err := walk(t); err != nil {
			return nil, nil, err
		}
	}
	return manifests, data, nil
}
