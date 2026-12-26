package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

// storedManifestIDs returns the dedup manifests of the runs on storage that
// known does not name: backups of a deleted Job that the user chose to keep,
// or that are not imported yet. The database says nothing about them, so
// without this their data would look unused (#1044).
//
// A run that cannot be read is an error, because it may refer to data.
func storedManifestIDs(adapter storage.Adapter, destType string, known []string, unseal manifestUnsealer) ([]dedup.ID, error) {
	skip := make(map[string]struct{}, 2*len(known))
	for _, p := range known {
		clean := strings.Trim(path.Clean(p), "/")
		skip[clean] = struct{}{}
		// S3 lists a path under the name it stored it as. Nowhere else may
		// "Job A" stand for "Job_A", which can be another Job's.
		if destType == "s3" {
			skip[storage.StoredPath(destType, clean)] = struct{}{}
		}
	}
	jobDirs, err := adapter.List("")
	if err != nil {
		if storage.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the destination: %w", err)
	}
	var ids []dedup.ID
	for _, jobDir := range jobDirs {
		if !jobDir.IsDir || path.Clean(jobDir.Path) == dedup.RepoRoot {
			continue
		}
		runDirs, err := adapter.List(jobDir.Path)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", jobDir.Path, err)
		}
		for _, runDir := range runDirs {
			dir := strings.Trim(path.Clean(runDir.Path), "/")
			if _, ok := skip[dir]; ok || !runDir.IsDir {
				continue
			}
			m, _, err := readRunManifest(adapter, dir, unseal)
			if errors.Is(err, errManifestInvalid) {
				// No backup, or one that cannot be imported either.
				if !storage.IsNotExist(err) {
					log.Printf("runner: %s has no usable manifest, so none of its data is kept: %v", dir, err)
				}
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("the backup in %s is not in this Vault's database and cannot be read, so the data it needs is not known; import or remove it first: %w", dir, err)
			}
			metadata, err := json.Marshal(map[string]any{"item_manifests": m["item_manifests"]})
			if err != nil {
				return nil, fmt.Errorf("manifest of %s: %w", dir, err)
			}
			if m["item_manifests"] == nil {
				continue // a classic run
			}
			runIDs, err := itemManifestIDs(string(metadata))
			if err != nil {
				return nil, fmt.Errorf("manifest of %s: %w", dir, err)
			}
			ids = append(ids, runIDs...)
		}
	}
	return ids, nil
}

// repoUnsealer reads the run manifests of a Deduplicated Destination, which are
// always sealed with the repository's own key. One sealed with a Backup
// Passphrase belongs to a classic run, which has no data in the repository.
func repoUnsealer(repo *dedup.Repo) manifestUnsealer {
	return func(env manifestEnvelope) ([]byte, error) {
		if env.Key == "age" {
			return nil, fmt.Errorf("%w: it is the manifest of a classic backup", errManifestInvalid)
		}
		return unsealManifest(env, func() (*dedup.Repo, error) { return repo, nil }, "")
	}
}

// DestinationSharing returns the name of another Destination that stores its
// backups in the same place as dest, or "" when there is none. dest may be new.
func DestinationSharing(d *db.DB, dest db.StorageDestination, relevant func(db.StorageDestination) bool) (string, error) {
	all, err := d.ListStorageDestinations()
	if err != nil {
		return "", fmt.Errorf("list storage destinations: %w", err)
	}
	for _, other := range all {
		if other.ID != dest.ID && relevant(other) && SameStorageLocation(dest, other) {
			return other.Name, nil
		}
	}
	return "", nil
}

// CheckDedupLocation refuses a second Deduplicated Destination for one
// repository: each keeps its own index of it, so a cleanup of one breaks the
// other (#1044).
func CheckDedupLocation(d *db.DB, dest db.StorageDestination) error {
	if !dest.DedupEnabled {
		return nil
	}
	name, err := DestinationSharing(d, dest, func(o db.StorageDestination) bool { return o.DedupEnabled })
	if err != nil {
		return err
	}
	if name != "" {
		return fmt.Errorf("%w: %q", ErrDedupLocationShared, name)
	}
	return nil
}

// ErrDedupLocationShared wraps the name of the Destination that is there already.
var ErrDedupLocationShared = errors.New("another Deduplicated Destination already uses this location; use that one, or choose another folder")

// locationKeys are the settings that say where a Destination is. "path" is the
// folder of a local Destination and the old name of base_path elsewhere.
var locationKeys = []string{"host", "share", "export", "bucket", "endpoint", "url", "base_path"}

// SameStorageLocation reports whether two Destinations store in the same place,
// as far as their settings show.
func SameStorageLocation(a, b db.StorageDestination) bool {
	if a.Type != b.Type {
		return false
	}
	if a.Type == "local" {
		pa, pb := extractLocalDestPath(a.Config), extractLocalDestPath(b.Config)
		return pa != "" && pb != "" && resolveOrphanPath(pa) == resolveOrphanPath(pb)
	}
	ca, okA := locationOf(a.Type, a.Config)
	cb, okB := locationOf(b.Type, b.Config)
	return okA && okB && ca == cb
}

// defaultPorts are the ports the adapters use when a Destination names none.
var defaultPorts = map[string]int{"sftp": 22, "smb": 445}

func locationOf(destType, config string) (string, bool) {
	var cfg map[string]any
	if json.Unmarshal([]byte(config), &cfg) != nil {
		return "", false
	}
	text := func(key string) string {
		s, _ := cfg[key].(string)
		return strings.Trim(strings.TrimSpace(s), "/")
	}
	var b strings.Builder
	for _, key := range locationKeys {
		value := text(key)
		if key == "base_path" && value == "" {
			value = text("path")
		}
		if key == "host" || key == "share" || key == "url" || key == "endpoint" {
			value = strings.ToLower(value)
		}
		b.WriteString(value + "\x00")
	}
	port := defaultPorts[destType]
	if set, ok := cfg["port"].(float64); ok && set != 0 {
		port = int(set)
	}
	fmt.Fprintf(&b, "%d", port)
	return b.String(), true
}
