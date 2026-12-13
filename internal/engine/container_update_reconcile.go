package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// UpdateOwnerLabel marks a container Vault created to replace another in a
// post-backup update (#801); its value is the replaced container's ID. The
// repair of an interrupted update removes a container holding the name only
// when it carries this label for the journalled original (or has the
// journalled new ID), so it never removes a container someone else made.
const UpdateOwnerLabel = "net.tinkerologie.vault.update-of"

// reconcileStepTimeout bounds each Docker call of a repair; the caller's
// context bounds the whole repair (R2-6).
var reconcileStepTimeout = 20 * time.Second

// ReconcileResult is what repairing one interrupted update did.
type ReconcileResult struct {
	// Actions lists the repairs made, in plain words.
	Actions []string
	// Down reports that the container is not running afterwards.
	Down bool
	// Attention explains what Vault left alone for the operator to check
	// (a container it does not own holds the name, the original is gone, a
	// stale update left a container stopped). The repair is over: the
	// journal row is closed and the operator told.
	Attention string
	// Err is set when the repair could not finish now; the journal row is
	// kept and tried again.
	Err error
	// Unreachable marks an Err where Docker did not answer (connection
	// refused, timed out), which does not count against the retry bound.
	Unreachable bool
}

// replacementPhase reports whether the update may have created a
// replacement container by phase.
func replacementPhase(phase string) bool {
	switch phase {
	case JournalCreating, JournalStarting, JournalVerified, JournalRollingBack:
		return true
	}
	return false
}

type reconcileContainer struct {
	id, name string
	running  bool
	labels   map[string]string
}

// ReconcileContainerUpdate repairs a container left by an update the daemon
// did not finish (#801), from its journal entry and Docker's current state.
// It only touches what the update owns, so it is safe whatever step the
// daemon died in, however old the row, and more than once:
//
//   - The original container is looked up first. If it is gone, nothing is
//     changed: either the update had finished (its replacement holds the
//     name) or someone removed it, which the operator is told about.
//   - A container holding the name is removed only when the update created
//     it (journalled new ID, or UpdateOwnerLabel for the original) and the
//     row is past the create; anything else holding the name is left alone.
//   - Verified: the replacement passed its health check; the original,
//     still renamed aside, is removed.
//   - Otherwise the original is renamed back from its rollback name and
//     started. A Hold is only started again.
//   - LeaveStopped (a stale row) restores names but starts nothing.
func (h *ContainerHandler) ReconcileContainerUpdate(ctx context.Context, e UpdateJournalEntry) ReconcileResult {
	cli, ok := h.cli.(updateDockerClient)
	if !ok {
		return ReconcileResult{Err: errors.New("the Docker client cannot recreate containers")}
	}
	var res ReconcileResult
	step := func(fn func(context.Context) error) error { return reconcileStep(ctx, fn) }
	fail := func(err error, format string, args ...any) ReconcileResult {
		res.Err = fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), err)
		res.Unreachable = dockerUnreachable(ctx, err)
		return res
	}
	inspect := func(ref string) (reconcileContainer, error) {
		var c reconcileContainer
		err := step(func(sctx context.Context) error {
			r, err := cli.ContainerInspect(sctx, ref, client.ContainerInspectOptions{})
			if err != nil {
				return err
			}
			c.id, c.name = r.Container.ID, strings.TrimPrefix(r.Container.Name, "/")
			c.running = r.Container.State != nil && r.Container.State.Running
			if r.Container.Config != nil {
				c.labels = r.Container.Config.Labels
			}
			return nil
		})
		return c, err
	}
	// made reports a container this update created; owned one it may
	// remove (only once the row is past the create).
	made := func(c reconcileContainer) bool {
		if e.Hold || c.id == e.OriginalID {
			return false
		}
		return (e.NewID != "" && c.id == e.NewID) || (e.OriginalID != "" && c.labels[UpdateOwnerLabel] == e.OriginalID)
	}
	owned := func(c reconcileContainer) bool { return replacementPhase(e.Phase) && made(c) }
	start := func(id, what string) bool {
		if e.LeaveStopped {
			res.Down = true
			res.Attention = fmt.Sprintf("%s was left stopped: the interrupted update is too old for Vault to start it without asking; start it from the Docker tab if it should run", what)
			return true
		}
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerStart(sctx, id, client.ContainerStartOptions{})
			return err
		}); err != nil {
			fail(err, "starting %s", what)
			return false
		}
		res.Actions = append(res.Actions, "started "+what)
		return true
	}

	orig, err := inspect(e.OriginalID)
	origGone := cerrdefs.IsNotFound(err)
	if err != nil && !origGone {
		return fail(err, "inspecting the original %s", e.Name)
	}
	holder, err := inspect(e.Name)
	holderGone := cerrdefs.IsNotFound(err)
	if err != nil && !holderGone {
		return fail(err, "inspecting %s", e.Name)
	}
	holderIsOrig := !holderGone && holder.id == e.OriginalID
	holderOurs := !holderGone && owned(holder)

	if origGone {
		// A stale row of an update that finished: its replacement holds
		// the name, whatever phase the row shows.
		holderOurs = !holderGone && made(holder)
		switch {
		case holderOurs && holder.running:
			// The update finished; only its journal row was left behind.
			return res
		case holderOurs && e.Phase == JournalVerified:
			start(holder.id, "the updated "+e.Name)
			return res
		case holderOurs:
			res.Down = true
			res.Attention = fmt.Sprintf("%s runs on its new image, but Vault could not confirm the update finished and the previous container is gone; %s is not running, so check it in the Docker tab", e.Name, e.Name)
			return res
		case holderGone:
			res.Down = true
			res.Attention = fmt.Sprintf("the original %s (%s) no longer exists and no container is named %s; Vault changed nothing", e.Name, ShortID(e.OriginalID), e.Name)
			return res
		default:
			res.Attention = fmt.Sprintf("the original %s (%s) no longer exists and %s is a container Vault did not create; Vault changed nothing", e.Name, ShortID(e.OriginalID), e.Name)
			return res
		}
	}

	if e.Phase == JournalVerified && !e.Hold {
		if !holderOurs {
			res.Attention = fmt.Sprintf("the updated %s is gone or was replaced by someone else; Vault left the previous container %s alone, so remove it when you no longer need it", e.Name, orig.name)
			return res
		}
		if orig.name == e.RollbackName {
			if err := step(func(sctx context.Context) error {
				_, err := cli.ContainerRemove(sctx, e.OriginalID, client.ContainerRemoveOptions{})
				return err
			}); err != nil && !cerrdefs.IsNotFound(err) {
				return fail(err, "removing the replaced container %s", orig.name)
			}
			res.Actions = append(res.Actions, "removed the replaced container "+orig.name)
		}
		if !holder.running {
			start(holder.id, "the updated "+e.Name)
		}
		return res
	}

	// Put the original back: first clear the name of the update's own
	// replacement, and only of that.
	if !holderGone && !holderIsOrig {
		if !holderOurs {
			res.Attention = fmt.Sprintf("%s is now a container Vault did not create (%s); Vault left it and the original (%s, named %s) alone", e.Name, ShortID(holder.id), ShortID(e.OriginalID), orig.name)
			return res
		}
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerRemove(sctx, holder.id, client.ContainerRemoveOptions{Force: true})
			return err
		}); err != nil && !cerrdefs.IsNotFound(err) {
			return fail(err, "removing the unverified new %s", e.Name)
		}
		res.Actions = append(res.Actions, "removed the unverified new container")
	}
	if !e.Hold && replacementPhase(e.Phase) && e.NewID != "" && e.NewID != holder.id && e.NewID != e.OriginalID {
		if stray, err := inspect(e.NewID); err == nil && owned(stray) {
			if err := step(func(sctx context.Context) error {
				_, err := cli.ContainerRemove(sctx, e.NewID, client.ContainerRemoveOptions{Force: true})
				return err
			}); err != nil && !cerrdefs.IsNotFound(err) {
				return fail(err, "removing the unverified new container %s", ShortID(e.NewID))
			}
			res.Actions = append(res.Actions, "removed the unverified new container")
		} else if err != nil && !cerrdefs.IsNotFound(err) {
			return fail(err, "inspecting the unverified new container")
		}
	}
	if orig.name != e.Name {
		if e.RollbackName == "" || orig.name != e.RollbackName {
			res.Attention = fmt.Sprintf("the original %s is now named %s, not the name Vault gave it; Vault left it alone", e.Name, orig.name)
			return res
		}
		if err := step(func(sctx context.Context) error {
			_, err := cli.ContainerRename(sctx, e.OriginalID, client.ContainerRenameOptions{NewName: e.Name})
			return err
		}); err != nil {
			return fail(err, "renaming %s back to %s", orig.name, e.Name)
		}
		res.Actions = append(res.Actions, fmt.Sprintf("renamed %s back to %s", orig.name, e.Name))
	}
	if !orig.running && !start(e.OriginalID, e.Name+" on its previous image") {
		return res
	}
	if !e.Hold && e.ImageRef != "" && e.OldDigest != "" {
		recordUnraidUpdateStatus(e.ImageRef, e.OldDigest, e.NewDigest)
	}
	return res
}

// reconcileStep runs fn at most twice, each attempt bounded by
// reconcileStepTimeout and by ctx. Not-found and conflict answers are final.
func reconcileStep(ctx context.Context, fn func(context.Context) error) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(err, ctx.Err())
			case <-time.After(updateRetryDelay):
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			return errors.Join(err, cerr)
		}
		sctx, cancel := context.WithTimeout(ctx, reconcileStepTimeout)
		err = fn(sctx)
		cancel()
		if err == nil || cerrdefs.IsNotFound(err) || cerrdefs.IsConflict(err) {
			return err
		}
	}
	return err
}

// dockerUnreachable reports an error where Docker did not answer.
func dockerUnreachable(ctx context.Context, err error) bool {
	return client.IsErrConnectionFailed(err) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) || ctx.Err() != nil
}
