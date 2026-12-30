package runner

import (
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/storage"
)

// ScanStorageOrphans walks a storage destination and returns every regular
// file whose path is not under any active restore point's storage_path for
// jobs targeting this destination. Used by the orphan-GC API to surface
// "files Vault doesn't recognise" before the user clicks delete.
//
// Returns (paths, totalBytes, error). paths are storage-relative, ordered
// lexicographically for stable UI rendering.
//
// What counts as an orphan:
//   - A file at the storage destination whose path does NOT begin with any
//     restore_point.storage_path of any job pointing at this destination.
//   - Vault-internal sidecars (e.g. "_vault/vault.db") are explicitly
//     excluded so the operator-installed safety-net isn't proposed for
//     deletion.
//   - Directory entries are not listed as orphans (only regular files).
func (r *Runner) ScanStorageOrphans(dest db.StorageDestination) ([]string, int64, error) {
	if dest.IsReadOnlyLegacy() {
		return nil, 0, fmt.Errorf("read-only legacy storage destination %q is excluded from orphan cleanup", dest.Name)
	}
	if err := checkOrphanCleanup(dest); err != nil {
		return nil, 0, err
	}
	adapter, err := deststore.Open(dest, destsupport.OrphanCleanup)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	// Collect any read-only legacy destinations so repaired or shared legacy
	// source paths can never be flagged or deleted as orphans when scanning an
	// original writable destination.
	var (
		destLocalRoot    string
		legacyLocalRoots []string
		sharedDestIDs    = make(map[int64]struct{})
	)
	if dest.Type == "local" {
		if p := extractLocalDestPath(dest.Config); p != "" {
			destLocalRoot = resolveOrphanPath(p)
		}
	}
	allDests, err := r.db.ListStorageDestinations()
	if err != nil {
		return nil, 0, fmt.Errorf("list storage destinations: %w", err)
	}
	for _, d := range allDests {
		// A second Destination for the same folder has its backups here too.
		if d.ID != dest.ID && SameStorageLocation(d, dest) {
			sharedDestIDs[d.ID] = struct{}{}
		}
		if !d.IsReadOnlyLegacy() {
			continue
		}
		if destLocalRoot != "" && d.Type == "local" {
			if p := extractLocalDestPath(d.Config); p != "" {
				legacyLocalRoots = append(legacyLocalRoots, resolveOrphanPath(p))
			}
		}
	}

	// Collect every active restore-point storage_path that belongs to this
	// destination across ALL jobs (Primary, Secondary, or detached Secondary).
	// Each path is treated as a prefix; any file underneath belongs to a known backup.
	jobs, err := r.db.ListJobs()
	if err != nil {
		return nil, 0, fmt.Errorf("list jobs: %w", err)
	}
	known := make([]string, 0, 32)
	for _, job := range jobs {
		// Missing rows would make live backups look orphaned, so a failure
		// here fails the whole scan.
		rps, err := r.db.ListRestorePoints(job.ID)
		if err != nil {
			return nil, 0, fmt.Errorf("list restore points for job %d: %w", job.ID, err)
		}
		for _, rp := range rps {
			if rp.StoragePath == "" {
				continue
			}
			effDest := db.EffectiveStorageDestID(rp, job)
			// A replicated job from a source with no fixed destination has no
			// destination of its own but keeps its files on one, so its paths
			// count as known everywhere.
			unbound := job.SourceID != 0 && effDest == 0
			_, shared := sharedDestIDs[effDest]
			if effDest == dest.ID || unbound || shared {
				known = append(known, strings.Trim(rp.StoragePath, "/"))
			}
		}
	}

	orphans := make([]string, 0, 32)
	var total int64
	if err := walkStorage(adapter, "", func(p string, size int64) {
		clean := strings.Trim(p, "/")
		if clean == "" {
			return
		}
		// Vault-internal artifacts are never orphans.
		if strings.HasPrefix(clean, "_vault/") || clean == "_vault" {
			return
		}
		// Any local file inside or overlapping a read-only legacy destination
		// root is protected from orphan cleanup.
		if destLocalRoot != "" && len(legacyLocalRoots) > 0 {
			full := resolveOrphanPath(filepath.Join(destLocalRoot, filepath.FromSlash(clean)))
			for _, legacyRoot := range legacyLocalRoots {
				if orphanPathWithin(full, legacyRoot) {
					return
				}
			}
		}
		// Belongs to a known restore point if its path falls under
		// any known prefix.
		for _, k := range known {
			if clean == k || strings.HasPrefix(clean, k+"/") {
				return
			}
		}
		orphans = append(orphans, p)
		total += size
	}); err != nil {
		return nil, 0, err
	}
	return orphans, total, nil
}

// checkOrphanCleanup refuses a Destination without orphan cleanup, and names the
// cleanup that a Deduplicated Destination has instead.
func checkOrphanCleanup(dest db.StorageDestination) error {
	err := dest.Check(destsupport.OrphanCleanup)
	if err != nil && dest.Supports(destsupport.Deduplication) {
		return fmt.Errorf("%w; a dedup destination uses chunk-store GC instead: call POST /api/v1/storage/%d/gc", err, dest.ID)
	}
	return err
}

// DeleteStorageOrphans deletes the requested paths after re-scanning to
// ensure each requested path is still genuinely orphaned. This guards
// against the case where a fresh backup ran between the user's scan and
// their delete click \xe2\x80\x94 we never delete a file that the current restore
// points reference.
//
// Returns (deletedCount, errorMessages). Per-path errors are collected
// and returned so the UI can surface them; one failure does not abort
// the rest of the deletion list.
func (r *Runner) DeleteStorageOrphans(dest db.StorageDestination, paths []string) (int, []string) {
	if dest.IsReadOnlyLegacy() {
		return 0, []string{fmt.Sprintf("read-only legacy storage destination %q is excluded from orphan cleanup", dest.Name)}
	}
	if err := checkOrphanCleanup(dest); err != nil {
		return 0, []string{err.Error()}
	}
	// The re-scan below and every delete must see one stable view: a backup's
	// files have no restore point row until it finishes, and imports and
	// replication syncs adopt files the same way. Refuse rather than wait, as
	// these writers can run for hours and this is a request handler.
	if !r.tryMarkStart() {
		return 0, []string{"daemon is shutting down"}
	}
	defer r.markFinish()
	if !r.mu.TryLock() {
		return 0, []string{"a backup or restore is running; try again when it finishes"}
	}
	defer r.mu.Unlock()
	release, ok := maintlock.TryExclusiveDestination(r.db, dest.ID)
	if !ok {
		return 0, []string{errDestinationAdopting.Error()}
	}
	defer release()

	currentOrphans, _, err := r.ScanStorageOrphans(dest)
	if err != nil {
		return 0, []string{fmt.Sprintf("rescan failed: %v", err)}
	}
	allowed := make(map[string]struct{}, len(currentOrphans))
	for _, p := range currentOrphans {
		allowed[p] = struct{}{}
	}

	adapter, adapterErr := deststore.Open(dest, destsupport.OrphanCleanup)
	if adapterErr != nil {
		return 0, []string{fmt.Sprintf("adapter: %v", adapterErr)}
	}
	defer storage.CloseAdapter(adapter)

	var (
		deleted int
		errors  []string
	)
	for _, p := range paths {
		if _, ok := allowed[p]; !ok {
			errors = append(errors, fmt.Sprintf("%s: no longer orphaned (skipped)", p))
			continue
		}
		if err := adapter.Delete(p); err != nil {
			errors = append(errors, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		deleted++
	}
	log.Printf("runner: orphan GC for %q: requested=%d, deleted=%d, errors=%d", dest.Name, len(paths), deleted, len(errors))
	return deleted, errors
}

// walkStorage recursively walks a storage adapter's tree, invoking cb for
// every regular file (not directories). path is storage-relative. Iterates
// breadth-first via a stack so deeply nested adapters don't blow Go's
// recursion budget on, say, S3 prefixes with millions of objects.
func walkStorage(adapter storage.Adapter, prefix string, cb func(string, int64)) error {
	stack := []string{prefix}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := adapter.List(cur)
		if err != nil {
			return fmt.Errorf("list %q: %w", cur, err)
		}
		for _, e := range entries {
			if e.IsDir {
				stack = append(stack, e.Path)
				continue
			}
			cb(e.Path, e.Size)
		}
	}
	return nil
}

func extractLocalDestPath(configJSON string) string {
	var cfg struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.Path)
}

func resolveOrphanPath(p string) string {
	cleaned := filepath.Clean(p)
	cur := cleaned
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func orphanPathWithin(candidate, root string) bool {
	if candidate == root {
		return true
	}
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
