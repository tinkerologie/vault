package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/moby/moby/client"
)

// MaxStopTimeoutSeconds caps a graceful container stop timeout (#798).
const MaxStopTimeoutSeconds = 600

// containerStartTimeout bounds one restart of a container Vault stopped. The
// restart runs on a detached context so a cancelled Backup Run still brings
// back what it took down.
const containerStartTimeout = 2 * time.Minute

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
	var seconds int
	switch v := settings["stop_timeout_seconds"].(type) {
	case int:
		seconds = v
	case int64:
		seconds = int(v)
	case float64:
		seconds = int(v)
	}
	return client.ContainerStopOptions{Timeout: StopTimeoutOption(seconds)}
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
// on, so every target ends either stopped or with an error to account for.
// Once ctx is done no further container is stopped.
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
		opts := client.ContainerStopOptions{Timeout: StopTimeoutOption(t.TimeoutSeconds)}
		if _, err := h.cli.ContainerStop(ctx, t.ID, opts); err != nil {
			res.Failed[t.Name] = fmt.Errorf("stopping container %s: %w", t.Name, err)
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
