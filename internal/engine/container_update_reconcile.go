package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// ReconcileResult is what repairing one interrupted update did.
type ReconcileResult struct {
	// Actions lists the repairs made, in plain words.
	Actions []string
	// Down reports that the container is not running afterwards.
	Down bool
	// Err is set when the repair could not finish; the journal row should
	// be kept and tried again.
	Err error
}

// ReconcileContainerUpdate repairs a container left by an update the daemon
// did not finish (#801), from its journal entry and Docker's current state,
// so it is safe to run whatever step the daemon died in, and more than once.
//
//   - Verified: the new container passed its health check; the original
//     (renamed aside) is removed, and the new one started if it is down.
//   - Any earlier phase: a container holding the name that is not the
//     original is an unverified replacement and is removed; the original is
//     renamed back and started. A Hold is started again.
func (h *ContainerHandler) ReconcileContainerUpdate(ctx context.Context, e UpdateJournalEntry) ReconcileResult {
	cli, ok := h.cli.(updateDockerClient)
	if !ok {
		return ReconcileResult{Err: errors.New("the Docker client cannot recreate containers")}
	}
	var res ReconcileResult
	step := func(fn func(context.Context) error) error { return retryStep(ctx, fn) }
	inspect := func(ref string) (string, bool, string, error) {
		var id, name string
		var running bool
		err := step(func(sctx context.Context) error {
			r, err := cli.ContainerInspect(sctx, ref, client.ContainerInspectOptions{})
			if err != nil {
				return err
			}
			id, name = r.Container.ID, strings.TrimPrefix(r.Container.Name, "/")
			running = r.Container.State != nil && r.Container.State.Running
			return nil
		})
		return id, running, name, err
	}
	start := func(id, what string) {
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerStart(sctx, id, client.ContainerStartOptions{})
			return err
		}); err != nil {
			res.Down = true
			res.Err = errors.Join(res.Err, fmt.Errorf("starting %s: %w", what, err))
			return
		}
		res.Actions = append(res.Actions, "started "+what)
	}

	if e.Phase == JournalVerified {
		if _, _, name, err := inspect(e.OriginalID); err == nil && name != e.Name {
			if err := step(func(sctx context.Context) error {
				_, err := cli.ContainerRemove(sctx, e.OriginalID, client.ContainerRemoveOptions{})
				return err
			}); err != nil {
				res.Err = fmt.Errorf("removing the replaced container %s: %w", name, err)
			} else {
				res.Actions = append(res.Actions, "removed the replaced container "+name)
			}
		} else if err != nil && !cerrdefs.IsNotFound(err) {
			res.Err = fmt.Errorf("inspecting the replaced container: %w", err)
		}
		id, running, _, err := inspect(e.Name)
		switch {
		case cerrdefs.IsNotFound(err):
			res.Down, res.Err = true, errors.Join(res.Err, fmt.Errorf("no container is named %s", e.Name))
		case err != nil:
			res.Err = errors.Join(res.Err, fmt.Errorf("inspecting %s: %w", e.Name, err))
		case !running:
			start(id, "the updated "+e.Name)
		}
		return res
	}

	// Remove an unverified replacement holding the name.
	if id, _, _, err := inspect(e.Name); err == nil && id != e.OriginalID {
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerRemove(sctx, id, client.ContainerRemoveOptions{Force: true})
			if cerrdefs.IsNotFound(err) {
				return nil
			}
			return err
		}); err != nil {
			res.Down = true
			res.Err = fmt.Errorf("removing the unverified new %s: %w", e.Name, err)
			return res
		}
		res.Actions = append(res.Actions, "removed the unverified new container")
	} else if err != nil && !cerrdefs.IsNotFound(err) {
		res.Err = fmt.Errorf("inspecting %s: %w", e.Name, err)
		return res
	}
	if e.NewID != "" && e.NewID != e.OriginalID {
		_ = step(func(sctx context.Context) error {
			_, err := cli.ContainerRemove(sctx, e.NewID, client.ContainerRemoveOptions{Force: true})
			if err == nil {
				res.Actions = append(res.Actions, "removed the unverified new container")
			}
			if cerrdefs.IsNotFound(err) {
				return nil
			}
			return err
		})
	}

	_, running, name, err := inspect(e.OriginalID)
	if cerrdefs.IsNotFound(err) {
		res.Down = true
		res.Err = fmt.Errorf("the original %s (%s) no longer exists", e.Name, ShortID(e.OriginalID))
		return res
	}
	if err != nil {
		res.Err = fmt.Errorf("inspecting the original %s: %w", e.Name, err)
		return res
	}
	if name != e.Name {
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerRename(sctx, e.OriginalID, client.ContainerRenameOptions{NewName: e.Name})
			return err
		}); err != nil {
			res.Err = fmt.Errorf("renaming %s back to %s: %w", name, e.Name, err)
		} else {
			res.Actions = append(res.Actions, fmt.Sprintf("renamed %s back to %s", name, e.Name))
		}
	}
	if !running {
		start(e.OriginalID, e.Name+" on its previous image")
	}
	if res.Err == nil && !e.Hold && e.ImageRef != "" && e.OldDigest != "" {
		recordUnraidUpdateStatus(e.ImageRef, e.OldDigest, e.NewDigest)
	}
	return res
}
