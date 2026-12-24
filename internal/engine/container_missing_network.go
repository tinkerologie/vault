package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// ContainerNetworkNeeds is what a saved container configuration needs from
// Docker before the restored container can start.
type ContainerNetworkNeeds struct {
	// Networks are the user-defined networks, sorted.
	Networks []string
	// Container is the name or ID of the container whose network this one
	// shares (network mode container:<x>), or "".
	Container string
}

// Empty reports whether the container needs nothing that can be missing.
func (n ContainerNetworkNeeds) Empty() bool { return len(n.Networks) == 0 && n.Container == "" }

// SavedContainerNetworkNeeds reads the needs from a backup's saved container
// configuration.
func SavedContainerNetworkNeeds(config []byte) (ContainerNetworkNeeds, error) {
	var inspect restoreInspect
	if err := json.Unmarshal(config, &inspect); err != nil {
		return ContainerNetworkNeeds{}, fmt.Errorf("parsing config: %w", err)
	}
	return inspect.networkNeeds(), nil
}

// ChunkedContainerNetworkNeeds is SavedContainerNetworkNeeds for a
// deduplicated backup.
func ChunkedContainerNetworkNeeds(repo ContainerRestoreRepository, id dedup.ID) (ContainerNetworkNeeds, error) {
	m, err := repo.GetManifest(id)
	if err != nil {
		return ContainerNetworkNeeds{}, err
	}
	config, err := containerReviewBlob(repo, m, containerInspectKey)
	if err != nil {
		return ContainerNetworkNeeds{}, err
	}
	return SavedContainerNetworkNeeds(config)
}

func (ri restoreInspect) networkNeeds() ContainerNetworkNeeds {
	if target, ok := strings.CutPrefix(ri.HostConfig.NetworkMode, "container:"); ok {
		return ContainerNetworkNeeds{Container: target}
	}
	names := map[string]bool{ri.HostConfig.NetworkMode: true}
	for name := range ri.NetworkSettings.Networks {
		names[name] = true
	}
	for _, builtIn := range []string{"", network.NetworkDefault, network.NetworkBridge, network.NetworkHost, network.NetworkNone} {
		delete(names, builtIn)
	}
	return ContainerNetworkNeeds{Networks: slices.Sorted(maps.Keys(names))}
}

// DockerNetworks is what one look at Docker found.
type DockerNetworks struct {
	networks   map[string]bool // names and IDs
	containers []dockerContainerRef
}

type dockerContainerRef struct {
	id    string
	names []string
}

// ReadDockerNetworks lists Docker's networks and containers. It compares names
// itself instead of asking Docker for each one, because the names come from a
// backup.
func (h *ContainerHandler) ReadDockerNetworks(ctx context.Context) (DockerNetworks, error) {
	list, err := h.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return DockerNetworks{}, fmt.Errorf("listing Docker networks: %w", err)
	}
	found := DockerNetworks{networks: make(map[string]bool, 2*len(list.Items))}
	for _, n := range list.Items {
		found.networks[n.Name], found.networks[n.ID] = true, true
	}
	containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return DockerNetworks{}, fmt.Errorf("listing Docker containers: %w", err)
	}
	for _, c := range containers.Items {
		found.containers = append(found.containers, dockerContainerRef{id: c.ID, names: c.Names})
	}
	return found, nil
}

// Missing returns the part of needs that Docker does not have.
func (d DockerNetworks) Missing(needs ContainerNetworkNeeds) ContainerNetworkNeeds {
	var missing ContainerNetworkNeeds
	for _, name := range needs.Networks {
		if !d.networks[name] {
			missing.Networks = append(missing.Networks, name)
		}
	}
	if needs.Container != "" && !slices.ContainsFunc(d.containers, func(c dockerContainerRef) bool {
		return c.id == needs.Container || slices.Contains(c.names, "/"+strings.TrimPrefix(needs.Container, "/")) ||
			len(needs.Container) >= shortIDLen && strings.HasPrefix(c.id, needs.Container)
	}) {
		missing.Container = needs.Container
	}
	return missing
}

// shortIDLen is the length of the container ID that Docker shows.
const shortIDLen = 12

// Warnings tells a person what to do about each missing network of the
// container called name.
func (n ContainerNetworkNeeds) Warnings(name string) []string {
	var out []string
	for _, missing := range n.Networks {
		out = append(out, fmt.Sprintf("Docker network %q does not exist on this server. Create it before you start %s.", missing, name))
	}
	if n.Container != "" {
		target := n.Container
		if isHex64(target) {
			target = ShortID(target)
		}
		out = append(out, fmt.Sprintf("%s uses the network of container %q, which does not exist on this server. Set its network again before you start it.", name, target))
	}
	return out
}

// missingNetworksTimeout bounds the check after a restore. The restore has
// already succeeded, so a Docker that does not answer must not hold it up. A
// var for tests.
var missingNetworksTimeout = 15 * time.Second

func (h *ContainerHandler) warnMissingNetworks(ctx context.Context, name string, inspect restoreInspect) {
	needs := inspect.networkNeeds()
	if needs.Empty() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, missingNetworksTimeout)
	defer cancel()
	found, err := h.ReadDockerNetworks(ctx)
	if err != nil {
		log.Printf("engine: restore: could not check the networks of %s: %v", name, err)
		RestoreWarningsFrom(ctx).add(fmt.Sprintf("Vault could not ask Docker whether the networks that %s needs exist.", name))
		return
	}
	for _, w := range found.Missing(needs).Warnings(name) {
		log.Printf("engine: restore: WARNING %s", w)
		RestoreWarningsFrom(ctx).add(w)
	}
}

// RestoreWarnings collects what a person must know about a restore that
// succeeded. The runner attaches one per item.
type RestoreWarnings struct {
	mu   sync.Mutex
	list []string
}

func (w *RestoreWarnings) add(message string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, message)
}

// List returns the warnings in the order they were raised.
func (w *RestoreWarnings) List() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.list)
}

type restoreWarningsKey struct{}

// WithRestoreWarnings attaches w to ctx.
func WithRestoreWarnings(ctx context.Context, w *RestoreWarnings) context.Context {
	return context.WithValue(ctx, restoreWarningsKey{}, w)
}

// RestoreWarningsFrom returns the collector on ctx, or nil.
func RestoreWarningsFrom(ctx context.Context) *RestoreWarnings {
	w, _ := ctx.Value(restoreWarningsKey{}).(*RestoreWarnings)
	return w
}
