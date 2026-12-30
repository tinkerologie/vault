package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/tinkerologie/vault/internal/db"
)

// MaxStopTimeoutSeconds caps a graceful container stop timeout (#798).
const MaxStopTimeoutSeconds = 600

// containerStartTimeout bounds one restart of a container Vault stopped. The
// restart runs on a detached context so a cancelled Backup Run still brings
// back what it took down.
const containerStartTimeout = 2 * time.Minute

// dockerDefaultStopSeconds is Docker's stop timeout when none is set.
const dockerDefaultStopSeconds = 10

// stopGrace is added to a graceful stop timeout to bound the API call that
// waits for it, and bounds the re-inspect after a failed stop.
const stopGrace = 30 * time.Second

// detachedStopCtx returns a context for a docker stop that an operator
// cancel cannot cut short: once SIGTERM is sent the daemon finishes the stop
// anyway, so abandoning the call only loses track of a container Vault took
// down. It is bounded by the graceful timeout plus stopGrace.
func detachedStopCtx(ctx context.Context, timeout *int) (context.Context, context.CancelFunc) {
	seconds := dockerDefaultStopSeconds
	if timeout != nil {
		seconds = *timeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), time.Duration(seconds)*time.Second+stopGrace)
}

// withOwnStopTimeout makes the stop timeout Docker will use explicit, so
// detachedStopCtx bounds the call by it: with no Vault timeout Docker uses
// the container's own StopTimeout (own), which may be far above its 10 s
// default. An unlimited (negative) or oversized own timeout is capped at
// MaxStopTimeoutSeconds, so the stop always ends and Vault knows when.
func withOwnStopTimeout(opts client.ContainerStopOptions, own *int) client.ContainerStopOptions {
	if opts.Timeout != nil || own == nil {
		return opts
	}
	t := *own
	if t < 0 || t > MaxStopTimeoutSeconds {
		t = MaxStopTimeoutSeconds
	}
	opts.Timeout = &t
	return opts
}

// ownStopTimeout returns a container's own StopTimeout, or nil.
func ownStopTimeout(c *container.Config) *int {
	if c == nil {
		return nil
	}
	return c.StopTimeout
}

// stoppedDespiteError reports whether a container whose stop call failed is
// nevertheless no longer running, checked on a detached, bounded context.
func (h *ContainerHandler) stoppedDespiteError(ctx context.Context, id string) bool {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
	defer cancel()
	inspect, err := h.cli.ContainerInspect(checkCtx, id, client.ContainerInspectOptions{})
	return err == nil && (inspect.Container.State == nil || !inspect.Container.State.Running)
}

// stopForBackup stops a running container before its volumes are archived
// (one_by_one). The stop is detached from cancellation; if it fails but the
// container went down anyway, the container is started again before the
// error is returned, so a failed stop never leaves it down.
func (h *ContainerHandler) stopForBackup(ctx context.Context, id, name string, settings map[string]any) error {
	opts := containerStopOptions(settings)
	if opts.Timeout == nil {
		if res, err := h.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); err == nil {
			opts = withOwnStopTimeout(opts, ownStopTimeout(res.Container.Config))
		}
	}
	stopCtx, cancel := detachedStopCtx(ctx, opts.Timeout)
	defer cancel()
	_, err := h.cli.ContainerStop(stopCtx, id, opts)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("stopping container %s: %w", name, err)
	if h.stoppedDespiteError(ctx, id) {
		if startErr := h.StartContainer(ctx, id); startErr != nil {
			return errors.Join(err, startErr)
		}
	}
	return err
}

// Close releases the Docker client.
func (h *ContainerHandler) Close() error {
	if c, ok := h.cli.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// StopTimeoutOption converts a stop timeout in seconds to the Docker API
// option. 0 or less returns nil, which means the container's own StopTimeout
// or the daemon default (10 s); larger values are capped at
// MaxStopTimeoutSeconds.
func StopTimeoutOption(seconds int) *int {
	if seconds <= 0 {
		return nil
	}
	t := min(seconds, MaxStopTimeoutSeconds)
	return &t
}

// containerStopOptions builds the stop options for a backup item from its
// resolved "stop_timeout_seconds" setting (set by the runner).
func containerStopOptions(settings map[string]any) client.ContainerStopOptions {
	return client.ContainerStopOptions{Timeout: StopTimeoutOption(db.ItemStopTimeoutSeconds(settings))}
}

// ContainerStopTarget names one container for an ordered batch stop.
type ContainerStopTarget struct {
	ID   string
	Name string
	// TimeoutSeconds is the graceful stop timeout; 0 means Docker's default.
	TimeoutSeconds int
}

// BatchStopResult reports an ordered batch stop.
type BatchStopResult struct {
	// Stopped lists, in stop order, the containers this call stopped. Only
	// these may be restarted: a container that was not running is never
	// started by Vault.
	Stopped []ContainerStopTarget
	// Failed maps a container name to its inspect or stop error.
	Failed map[string]error
}

// StopContainersInOrder stops each running target in the order given (the
// caller passes the stop order). A failure is recorded and the batch goes
// on, so every target ends either stopped or with an error to account for;
// a target whose stop failed but which went down anyway is in both Stopped
// and Failed. Each stop is detached from ctx; once ctx is done no further
// container is stopped.
func (h *ContainerHandler) StopContainersInOrder(ctx context.Context, targets []ContainerStopTarget) BatchStopResult {
	res := BatchStopResult{Failed: map[string]error{}}
	for _, t := range targets {
		if ctx.Err() != nil {
			break
		}
		inspect, err := h.cli.ContainerInspect(ctx, t.ID, client.ContainerInspectOptions{})
		if err != nil {
			res.Failed[t.Name] = fmt.Errorf("inspecting container %s: %w", t.Name, err)
			continue
		}
		if inspect.Container.State == nil || !inspect.Container.State.Running {
			continue
		}
		opts := withOwnStopTimeout(client.ContainerStopOptions{Timeout: StopTimeoutOption(t.TimeoutSeconds)}, ownStopTimeout(inspect.Container.Config))
		stopCtx, cancel := detachedStopCtx(ctx, opts.Timeout)
		_, err = h.cli.ContainerStop(stopCtx, t.ID, opts)
		cancel()
		if err != nil {
			res.Failed[t.Name] = fmt.Errorf("stopping container %s: %w", t.Name, err)
			// It was running; if it is down now Vault took it down and
			// must bring it back.
			if h.stoppedDespiteError(ctx, t.ID) {
				res.Stopped = append(res.Stopped, t)
			}
			continue
		}
		res.Stopped = append(res.Stopped, t)
	}
	return res
}

// StartContainer starts one container Vault stopped. It deliberately ignores
// ctx cancellation (keeping only its values) and applies its own bound, so a
// cancelled Backup Run never leaves a container down.
func (h *ContainerHandler) StartContainer(ctx context.Context, id string) error {
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), containerStartTimeout)
	defer cancel()
	if _, err := h.cli.ContainerStart(startCtx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("starting container %s: %w", id, err)
	}
	return nil
}

// ContainerProbe is what a batch orchestrator (Container Groups and
// stop_all, #800) needs to know about a container before stopping anything.
type ContainerProbe struct {
	// ID is the container's current ID (resolved by name when the stored
	// one is stale).
	ID string
	// Running reports whether the container is up.
	Running bool
	// Sources lists the resolved source of every volume its backup would
	// read, with the archive's own filters: the input to a shared snapshot
	// plan.
	Sources []string
	// Changed reports whether any of those volumes holds a file modified
	// after the item's changed_since. Always true for a full backup.
	Changed bool
}

// ProbeContainer inspects a container item read-only. The change check
// compares modification times only (no parent listing), except that a single file
// counts as changed when the backup archives it on every run (#1084); the container's own
// backup still runs its complete check, so a false "unchanged" can only cost
// group atomicity, never a live read of a changed volume.
func (h *ContainerHandler) ProbeContainer(ctx context.Context, item BackupItem) (ContainerProbe, error) {
	id, _ := item.Settings["id"].(string)
	if id == "" {
		id = item.Name
	}
	res, err := h.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		res, err = h.cli.ContainerInspect(ctx, item.Name, client.ContainerInspectOptions{})
		if err != nil {
			return ContainerProbe{}, fmt.Errorf("inspecting container %s: %w", item.Name, err)
		}
	}
	inspect := res.Container
	exclusions := containerExclusionsWithLabels(item.Settings, containerLabels(inspect))
	includedMounts := extractIncludedMounts(item.Settings)
	appdataOnly := extractAppdataOnly(item.Settings)
	prefixes := effectiveAppdataPrefixes(extractAppdataPath(item.Settings))
	p := ContainerProbe{
		ID:      inspect.ID,
		Running: inspect.State != nil && inspect.State.Running,
		Sources: snapshotSources(inspect.Mounts, exclusions, includedMounts, appdataOnly, prefixes),
		Changed: true,
	}
	if p.ID == "" {
		p.ID = id
	}
	if since, ok := parseChangedSince(item.Settings); ok {
		_, changed, err := anyVolumeChangedSince(ctx, inspect.Mounts, exclusions, includedMounts, appdataOnly, prefixes, volumeSince(item.Settings, since), nil, nil, nil)
		if err != nil {
			return ContainerProbe{}, fmt.Errorf("checking %s for changes: %w", item.Name, err)
		}
		// Its own backup archives a single file in full and stops for it. Only a
		// Deduplicated Destination's parent can show that the file is the same.
		if streams, _ := item.Settings[SettingStreamedCapture].(bool); !streams {
			changed = changed || slices.ContainsFunc(p.Sources, func(source string) bool {
				info, err := os.Lstat(source)
				return err == nil && !info.IsDir() && !unsupportedInode(info)
			})
		}
		p.Changed = changed
	}
	return p, nil
}
