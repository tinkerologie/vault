package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// The network check reads each selected container's saved configuration from
// storage, then asks Docker once. Both steps are bounded, because the whole
// pre-flight has to answer within the Unraid proxy's 10 s limit. Vars for tests.
var (
	networkReadBudget   = 4 * time.Second
	networkDockerBudget = 2 * time.Second
)

// networkCheckReads is how many saved configurations are read at once.
const networkCheckReads = 4

// readDockerNetworks looks at Docker's networks. A var for tests.
var readDockerNetworks = func(ctx context.Context) (engine.DockerNetworks, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return engine.DockerNetworks{}, err
	}
	defer func() { _ = h.Close() }()
	return h.ReadDockerNetworks(ctx)
}

// checkContainerNetworks warns about each Docker network that a selected
// container needs and this server does not have (#1004). Networks are not in
// a backup, so a new or rebuilt server usually lacks them. It never blocks: the
// container's data can be restored all the same. The result is false when no
// container is selected.
func (r *Runner) checkContainerNetworks(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, opts PreflightRestoreOptions) (PreflightCheck, bool) {
	names := selectedContainers(rp, opts)
	if len(names) == 0 {
		return PreflightCheck{}, false
	}
	c := PreflightCheck{ID: "networks", Label: "Docker networks"}

	saved, err := r.openSavedContainers(ctx, dest, rp, opts.Passphrase)
	if err != nil {
		log.Printf("runner: preflight: networks: %v", err)
		c.Status, c.Detail = "skip", "Vault could not open the Destination, so this was not checked."
		return c, true
	}
	needs, unread := savedNetworkNeeds(ctx, saved, names)
	var warnings []string
	if len(needs) > 0 {
		dockerCtx, cancel := context.WithTimeout(ctx, networkDockerBudget)
		defer cancel()
		found, err := readDockerNetworks(dockerCtx)
		if err != nil {
			log.Printf("runner: preflight: networks: %v", err)
			c.Status, c.Detail = "skip", "Vault could not ask Docker which networks exist, so this was not checked."
			return c, true
		}
		for _, name := range names {
			missing := found.Missing(needs[name])
			// A container restored in the same run brings its name back.
			if slices.Contains(names, missing.Container) {
				missing.Container = ""
			}
			warnings = append(warnings, missing.Warnings(name)...)
			if target := found.StaleAfterRestore(needs[name], names); target != "" {
				warnings = append(warnings, fmt.Sprintf("%s uses the network of container %q by its ID, and this restore gives %q a new ID. Set the network of %s again after the restore.", name, target, target, name))
			}
		}
	}
	if len(unread) > 0 {
		warnings = append(warnings, fmt.Sprintf("Vault could not read the saved settings of %s, so it did not check their networks. The restore itself reports a missing network.", strings.Join(unread, ", ")))
	}
	switch {
	case len(warnings) == 0:
		c.Status, c.Detail = "ok", "Every Docker network that the selected containers need exists."
	case len(unread) > 0 && len(warnings) == 1:
		c.Status, c.Detail = "skip", warnings[0]
	default:
		c.Status, c.Detail = "warn", strings.Join(warnings, " ")
	}
	return c, true
}

// selectedContainers returns the selected containers, or every container in
// the Restore Point when nothing is selected, sorted.
func selectedContainers(rp db.RestorePoint, opts PreflightRestoreOptions) []string {
	types := rp.RecordedItemTypes()
	var names []string
	if len(opts.Items) == 0 {
		for name, itemType := range types {
			if itemType == "container" {
				names = append(names, name)
			}
		}
	}
	for _, name := range opts.Items {
		itemType := opts.ItemTypes[name]
		if itemType == "" {
			itemType = types[name]
		}
		if itemType == "container" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// savedContainers reads the saved configuration of containers in a Restore Point.
type savedContainers struct {
	needs func(ctx context.Context, name string) (engine.ContainerNetworkNeeds, error)
	close func()
}

func (r *Runner) openSavedContainers(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, passphrase string) (savedContainers, error) {
	if isPBS(dest) {
		return openSavedPBSContainers(ctx, dest, rp)
	}
	adapter, err := deststore.Open(dest, destsupport.Restore)
	if err != nil {
		return savedContainers{}, err
	}
	// The first read opens the repository, within its own time limit.
	var once sync.Once
	var repo *dedup.Repo
	var repoErr error
	return savedContainers{
		needs: func(ctx context.Context, name string) (engine.ContainerNetworkNeeds, error) {
			return r.savedContainerNeeds(ctx, adapter, func() (*dedup.Repo, error) {
				once.Do(func() { repo, repoErr = r.openExistingDedupRepoContext(ctx, adapter, dest, passphrase) })
				return repo, repoErr
			}, rp, name, passphrase)
		},
		close: func() { storage.CloseAdapter(adapter) },
	}, nil
}

// savedNetworkNeeds reads what each container needs. It leaves out containers
// that need nothing, and returns the names it could not read in time
// separately. A read that ignores ctx is left to end by itself, so this
// takes over saved and closes it after the last read.
//
// Reading a deduplicated configuration needs the chunk index. On a new server
// the first read fills the local cache, as the wizard's write targets do; an
// index too large for the budget leaves the check undone, never wrong.
func savedNetworkNeeds(ctx context.Context, saved savedContainers, names []string) (map[string]engine.ContainerNetworkNeeds, []string) {
	ctx, cancel := context.WithTimeout(ctx, networkReadBudget)
	defer cancel()
	type read struct {
		name string
		need engine.ContainerNetworkNeeds
		err  error
	}
	results := make(chan read, len(names)) // holds every result, so no reader blocks
	slots := make(chan struct{}, networkCheckReads)
	var readers sync.WaitGroup
	for _, name := range names {
		readers.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			need, err := saved.needs(ctx, name)
			results <- read{name, need, err}
		})
	}
	go func() {
		readers.Wait()
		saved.close()
	}()
	needs := make(map[string]engine.ContainerNetworkNeeds)
	unread := slices.Clone(names)
	for range names {
		select {
		case got := <-results:
			if got.err != nil {
				log.Printf("runner: preflight: networks of %s: %v", got.name, got.err)
				continue
			}
			unread = slices.DeleteFunc(unread, func(name string) bool { return name == got.name })
			if !got.need.Empty() {
				needs[got.name] = got.need
			}
		case <-ctx.Done():
			return needs, unread
		}
	}
	return needs, unread
}

func (r *Runner) savedContainerNeeds(ctx context.Context, adapter storage.Adapter, openRepo func() (*dedup.Repo, error), rp db.RestorePoint, name, passphrase string) (engine.ContainerNetworkNeeds, error) {
	if err := ctx.Err(); err != nil {
		return engine.ContainerNetworkNeeds{}, err
	}
	id, chunked, err := rp.ItemManifest(name)
	if err != nil {
		return engine.ContainerNetworkNeeds{}, err
	}
	if chunked {
		repo, err := openRepo()
		if err != nil {
			return engine.ContainerNetworkNeeds{}, err
		}
		return engine.ChunkedContainerNetworkNeeds(repo, id)
	}
	// A restore takes the configuration from the newest step that has one.
	chain, _ := walkRestoreChain(ctx, r.db, rp, 0)
	for _, step := range slices.Backward(chain) {
		files, err := storage.ListContext(ctx, adapter, path.Join(step.StoragePath, name))
		if storage.IsNotExist(err) {
			continue
		}
		if err != nil {
			return engine.ContainerNetworkNeeds{}, err
		}
		for _, file := range files {
			if localRestoreName(path.Base(file.Path)) != "config.json" {
				continue
			}
			config, err := readApprovedRestoreMetadata(ctx, adapter, file, passphrase, engine.ContainerReviewMetadataLimit)
			if err != nil {
				return engine.ContainerNetworkNeeds{}, err
			}
			return engine.SavedContainerNetworkNeeds(config)
		}
	}
	return engine.ContainerNetworkNeeds{}, errors.New("the backup has no saved container configuration")
}
