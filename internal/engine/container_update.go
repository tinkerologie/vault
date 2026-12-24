package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Post-backup container auto-update (#801).
//
// After a Backup Run has backed up a container, Vault asks the registry
// (HEAD, see registry_digest.go) whether the container's tag names a new
// manifest, pulls it only then, and replaces the container with one created
// from the same configuration on the new image. The original container is
// never removed until the new one has passed its health check: it is stopped
// and renamed aside, so a failed create, start or health check puts it back
// under its own name and starts it again on the image it ran before.
//
// Every step is written to the caller's journal before it is taken, so a
// daemon killed part-way through leaves a record ReconcileContainerUpdate
// can repair from at the next start. The run's cancellation is honoured up
// to the stop; after it every step is detached and bounded. The abort
// context given to Replace (the daemon shutting down) cuts the health check
// short and rolls back with shortened step bounds.

// Update outcomes recorded per container item.
const (
	UpdateUpdated    = "updated"
	UpdateUpToDate   = "up_to_date"
	UpdateSkipped    = "skipped"
	UpdateRolledBack = "rolled_back"
	UpdateFailed     = "failed"
)

// Journal phases, written before the step they name.
const (
	JournalStopping    = "stopping"
	JournalRenaming    = "renaming"
	JournalCreating    = "creating"
	JournalStarting    = "starting"
	JournalVerified    = "verified"
	JournalRollingBack = "rolling_back"
)

// rollbackSuffix starts the name of the original container while its
// replacement is checked; the original's short ID follows, so the name
// cannot collide with another update's. Docker names allow
// [a-zA-Z0-9][a-zA-Z0-9_.-]*.
const rollbackSuffix = "-vault-rollback-"

// composeProjectLabel marks a container Docker Compose manages.
const composeProjectLabel = "com.docker.compose.project"

// Bounds of one container's update. Vars so tests can shorten them.
var (
	updatePullTimeout = 2 * time.Minute
	updateStepTimeout = time.Minute
	// updateShutdownStepTimeout bounds each step once the daemon is
	// shutting down, so a rollback ends well inside rc.vault's kill window.
	updateShutdownStepTimeout = 5 * time.Second
	// updateHealthTimeout is the least time a new container gets to become
	// healthy (or, without a HEALTHCHECK, to start running).
	updateHealthTimeout = 2 * time.Minute
	// updateHealthMax caps the wait for a HEALTHCHECK with a long start
	// period.
	updateHealthMax = 10 * time.Minute
	// updateObserveDefault is how long a container without a HEALTHCHECK
	// must keep running, without restarting, when the caller sets nothing.
	updateObserveDefault = 30 * time.Second
	// healthPollInterval is how often the health check inspects the new
	// container.
	healthPollInterval = 2 * time.Second
	// updateRetryDelay separates the two attempts of a rollback step.
	updateRetryDelay = 2 * time.Second
	// updateShutdownStopSeconds is the stop timeout an in-flight stop is cut
	// to once the daemon starts shutting down, so a group fits rc.vault's
	// kill window (R2-7).
	updateShutdownStopSeconds = 5
)

// UpdateHealthMaxSeconds is the documented cap of the HEALTHCHECK wait.
const UpdateHealthMaxSeconds = 600

// ContainerUpdateTarget is a container the runner asks to update: the ID it
// backed up, the name it runs under, and what the runner remembers about it.
type ContainerUpdateTarget struct {
	ID   string
	Name string
	// StopTimeoutSeconds is the graceful stop timeout; 0 means Docker's.
	StopTimeoutSeconds int
	// HealthObserve is how long a new container without a HEALTHCHECK must
	// keep running without a restart; 0 means updateObserveDefault.
	HealthObserve time.Duration
	// FailedDigest is a manifest digest whose update was rolled back; Vault
	// does not try it again.
	FailedDigest string
	// RetainedImageID is the image kept after this container's previous
	// update; it is removed once this update succeeds.
	RetainedImageID string
	// Journal records each step before it is taken. An error before the
	// stop cancels the update; later errors are logged.
	Journal func(UpdateJournalEntry) error
}

// UpdateJournalEntry is what a crash-safe journal row holds.
type UpdateJournalEntry struct {
	Phase        string
	Name         string
	OriginalID   string
	RollbackName string
	NewID        string
	ImageRef     string
	OldImageID   string
	NewImageID   string
	OldDigest    string
	NewDigest    string
	// Hold marks a Container Group member stopped only so its group is down
	// while another member is replaced.
	Hold bool
	// LeaveStopped is set by the caller for a stale row: the repair puts
	// names back but starts nothing (R2-5).
	LeaveStopped bool
}

// ContainerUpdateOutcome is what one container's update did.
type ContainerUpdateOutcome struct {
	Status string
	// Reason explains a skip.
	Reason string
	// Warning marks a skip the operator should look at.
	Warning bool
	// Error explains a rollback or failure.
	Error string
	// OldDigest and NewDigest are short sha256 digests for display.
	OldDigest, NewDigest string
	// RemoteDigest is the full manifest digest the registry offered.
	RemoteDigest string
	// OldImageID and NewImageID are Docker image IDs.
	OldImageID, NewImageID string
	// Registry is the registry host asked.
	Registry string
	// RateLimited reports a 429 from the registry; Private a registry that
	// wants credentials.
	RateLimited, Private bool
	// ContainerDown reports that the container is not running afterwards.
	ContainerDown bool
	// Interrupted reports an update rolled back while the daemon was shutting
	// down, which says nothing about the new image.
	Interrupted bool
	// LeftRenamed reports a container an interrupted update left under its
	// rollback name.
	LeftRenamed bool
	// RetainedImageID is the replaced image, kept until the next update.
	RetainedImageID string
	// RemovedImageID is the image kept from the previous update, removed now.
	RemovedImageID string
}

// updateDockerClient is what an update needs beyond the backup's client.
// The real moby client satisfies it.
type updateDockerClient interface {
	dockerClient
	ContainerRename(ctx context.Context, container string, options client.ContainerRenameOptions) (client.ContainerRenameResult, error)
	ImageRemove(ctx context.Context, image string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error)
	NetworkConnect(ctx context.Context, network string, options client.NetworkConnectOptions) (client.NetworkConnectResult, error)
}

var _ updateDockerClient = (*client.Client)(nil)

// ContainerUpdater updates the containers of one Backup Run. It remembers
// registries that rate-limited it, so it stops asking them for the rest of
// the run.
type ContainerUpdater struct {
	cli      updateDockerClient
	err      error
	registry ManifestChecker
	limited  map[string]bool
}

// NewUpdater returns the run's updater; a nil checker uses the HTTPS
// registry checker.
func (h *ContainerHandler) NewUpdater(registry ManifestChecker) *ContainerUpdater {
	if registry == nil {
		registry = NewRegistryChecker()
	}
	u := &ContainerUpdater{registry: registry, limited: map[string]bool{}}
	if cli, ok := h.cli.(updateDockerClient); ok {
		u.cli = cli
	} else {
		u.err = errors.New("the Docker client cannot recreate containers")
	}
	return u
}

// PendingContainerUpdate is a container whose tag now names a newer image,
// or (Hold) a Container Group member stopped while another is replaced. The
// runner stops it (Stop), then replaces it (Replace); Abandon undoes a stop
// that is not followed by a replacement.
type PendingContainerUpdate struct {
	cli      updateDockerClient
	target   ContainerUpdateTarget
	inspect  container.InspectResponse
	imageRef string
	imageCfg *dockerspec.DockerOCIImageConfig
	outcome  ContainerUpdateOutcome
	entry    UpdateJournalEntry
	hold     bool
	stopped  bool
	done     bool
}

func rollbackName(name, id string) string {
	short := id
	if len(short) > 12 {
		short = short[:12]
	}
	return name + rollbackSuffix + short
}

func skipped(reason string, warning bool) ContainerUpdateOutcome {
	return ContainerUpdateOutcome{Status: UpdateSkipped, Reason: reason, Warning: warning}
}

// stepCtx bounds one Docker call after the stop. It ignores cancellation of
// abort; once abort is done (the daemon is shutting down) the bound shrinks.
func stepCtx(abort context.Context) (context.Context, context.CancelFunc) {
	timeout := updateStepTimeout
	if abort.Err() != nil {
		timeout = updateShutdownStepTimeout
	}
	return context.WithTimeout(context.WithoutCancel(abort), timeout)
}

// Prepare checks whether a container may be updated and whether its tag
// names a new image. It returns a pending update when it pulled a different
// image; otherwise nil and the final outcome (skipped or up to date).
// Nothing is stopped or changed here, so it honours cancellation.
func (u *ContainerUpdater) Prepare(ctx context.Context, t ContainerUpdateTarget) (*PendingContainerUpdate, ContainerUpdateOutcome) {
	if u.err != nil {
		return nil, skipped(u.err.Error(), true)
	}
	cli := u.cli
	inspectCtx, cancel := context.WithTimeout(ctx, updateStepTimeout)
	defer cancel()
	res, err := cli.ContainerInspect(inspectCtx, t.ID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, skipped(fmt.Sprintf("cannot inspect the container: %v", err), true)
	}
	c := res.Container
	if c.Config == nil || c.HostConfig == nil {
		return nil, skipped("Docker returned no configuration for the container", true)
	}
	if name := strings.TrimPrefix(c.Name, "/"); name != t.Name {
		if strings.HasPrefix(name, t.Name+rollbackSuffix) {
			out := skipped(fmt.Sprintf("an interrupted update left it renamed %s; rename it back to %s and start it from the Docker tab", name, t.Name), true)
			out.LeftRenamed = true
			return nil, out
		}
		return nil, skipped("the container was replaced during the Backup Run", false)
	}
	if c.State == nil || !c.State.Running {
		return nil, skipped("the container is not running", false)
	}
	if reason := unpullableImage(c.Config.Image); reason != "" {
		return nil, skipped(reason, false)
	}
	if project := c.Config.Labels[composeProjectLabel]; project != "" {
		return nil, skipped(fmt.Sprintf("managed by Docker Compose (project %q)", project), false)
	}
	if c.HostConfig.AutoRemove {
		return nil, skipped("the container is removed when it stops (--rm)", false)
	}
	if reason, warn := blockedByOtherContainers(inspectCtx, cli, c); reason != "" {
		return nil, skipped(reason, warn)
	}
	oldImg, err := cli.ImageInspect(inspectCtx, c.Image)
	if err != nil {
		return nil, skipped(fmt.Sprintf("cannot inspect the image: %v", err), true)
	}
	if len(oldImg.RepoTags) == 0 {
		return nil, skipped("the image has no pullable repository tag (dangling)", false)
	}
	if len(oldImg.RepoDigests) == 0 {
		return nil, skipped("the image is local-only (never pulled from a registry)", false)
	}
	ref := c.Config.Image
	local := localManifestDigest(ref, oldImg.RepoDigests)
	locals := repoDigestsFor(ref, oldImg.RepoDigests)
	out := ContainerUpdateOutcome{OldImageID: c.Image, OldDigest: shortDigest(local)}

	if domain, _, _, err := registryRepoTag(ref); err == nil && u.limited[domain] {
		out.Status, out.Warning, out.RateLimited, out.Registry = UpdateSkipped, true, true, domain
		out.Reason = fmt.Sprintf("%s rate-limited Vault earlier in this Backup Run; not checked again until the next run", domain)
		return nil, out
	}
	remote, registry, err := u.registry.ManifestDigest(ctx, ref)
	out.Registry = registry
	switch {
	case errors.Is(err, ErrRegistryRateLimited):
		u.limited[registry] = true
		out.Status, out.Warning, out.RateLimited = UpdateSkipped, true, true
		out.Reason = fmt.Sprintf("%s is rate-limiting requests; Vault stops checking it for the rest of this Backup Run", registry)
		return nil, out
	case errors.Is(err, ErrRegistryUnauthorized):
		out.Status, out.Warning, out.Private = UpdateSkipped, true, true
		out.Reason = fmt.Sprintf("%s wants credentials for %s (a private image); Vault checks registries anonymously", registry, ref)
		return nil, out
	case err != nil:
		out.Status, out.Warning = UpdateSkipped, true
		out.Reason = fmt.Sprintf("could not check %s for a newer image: %v", registry, err)
		return nil, out
	}
	out.RemoteDigest, out.NewDigest = remote, shortDigest(remote)
	if remote == local || slices.Contains(locals, remote) {
		out.Status, out.NewImageID = UpdateUpToDate, c.Image
		out.OldDigest = shortDigest(remote)
		recordUnraidUpdateStatus(ref, remote, remote)
		return nil, out
	}
	if t.FailedDigest != "" && remote == t.FailedDigest {
		out.Status, out.Warning = UpdateSkipped, true
		out.Reason = fmt.Sprintf("%s still names %s, which failed and was rolled back on an earlier run; Vault waits for a different image", ref, shortDigest(remote))
		return nil, out
	}

	newImg, err := pullImage(ctx, cli, ref)
	if err != nil {
		out.Status, out.Warning = UpdateSkipped, true
		if strings.Contains(err.Error(), "toomanyrequests") || strings.Contains(err.Error(), "429") {
			u.limited[registry], out.RateLimited = true, true
		}
		out.Reason = fmt.Sprintf("could not pull %s: %v", ref, err)
		return nil, out
	}
	out.NewImageID = newImg.ID
	if newImg.ID == c.Image {
		// Same image under another index digest (an attestation or a
		// platform added): the tag's digest is now the remote one.
		out.Status = UpdateUpToDate
		recordUnraidUpdateStatus(ref, remote, remote)
		return nil, out
	}
	p := &PendingContainerUpdate{cli: cli, target: t, inspect: c, imageRef: ref, imageCfg: oldImg.Config, outcome: out}
	p.entry = UpdateJournalEntry{Name: t.Name, OriginalID: c.ID, RollbackName: rollbackName(t.Name, c.ID),
		ImageRef: ref, OldImageID: c.Image, NewImageID: newImg.ID, OldDigest: local, NewDigest: remote}
	return p, out
}

// Hold returns a running Container Group member to stop while another
// member is replaced, or nil when it is not running.
func (u *ContainerUpdater) Hold(ctx context.Context, t ContainerUpdateTarget) (*PendingContainerUpdate, error) {
	if u.err != nil {
		return nil, u.err
	}
	ictx, cancel := context.WithTimeout(ctx, updateStepTimeout)
	defer cancel()
	res, err := u.cli.ContainerInspect(ictx, t.ID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspecting %s: %w", t.Name, err)
	}
	if res.Container.State == nil || !res.Container.State.Running {
		return nil, nil
	}
	return &PendingContainerUpdate{cli: u.cli, target: t, inspect: res.Container, hold: true,
		entry: UpdateJournalEntry{Name: t.Name, OriginalID: res.Container.ID, Hold: true}}, nil
}

// unpullableImage returns why a container's image reference cannot be
// updated by pulling it, or "".
func unpullableImage(ref string) string {
	if ref == "" || strings.HasPrefix(ref, "sha256:") {
		return "the container was created from an image ID, which has no pullable repository tag"
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "the container's image has no pullable repository tag"
	}
	if _, pinned := named.(reference.Canonical); pinned {
		return "the image is pinned to an immutable digest"
	}
	return ""
}

// blockedByOtherContainers refuses a container whose network other
// containers share (network mode container:<it>): they would lose their
// network when its ID changes. It also refuses when another container
// already has the name the original would be renamed to; Vault never
// touches a container it did not journal.
func blockedByOtherContainers(ctx context.Context, cli updateDockerClient, c container.InspectResponse) (string, bool) {
	name := strings.TrimPrefix(c.Name, "/")
	aside := rollbackName(name, c.ID)
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Sprintf("cannot check which containers depend on it: %v", err), true
	}
	var dependants []string
	for _, other := range list.Items {
		otherName := ""
		if len(other.Names) > 0 {
			otherName = strings.TrimPrefix(other.Names[0], "/")
		}
		if otherName == aside {
			return fmt.Sprintf("a container named %s already exists; Vault leaves it alone", otherName), true
		}
		mode := container.NetworkMode(other.HostConfig.NetworkMode)
		if other.ID == c.ID || !mode.IsContainer() {
			continue
		}
		if dep := mode.ConnectedContainer(); dep == name || dep == c.ID || (len(dep) >= 12 && strings.HasPrefix(c.ID, dep)) {
			dependants = append(dependants, otherName)
		}
	}
	if len(dependants) > 0 {
		slices.Sort(dependants)
		return fmt.Sprintf("other containers share its network (%s); update them together outside Vault", strings.Join(dependants, ", ")), false
	}
	return "", false
}

// pullImage pulls ref within updatePullTimeout and returns the image the tag
// names afterwards. Anonymous: no registry credentials are sent.
func pullImage(ctx context.Context, cli dockerClient, ref string) (client.ImageInspectResult, error) {
	pullCtx, cancel := context.WithTimeout(ctx, updatePullTimeout)
	defer cancel()
	resp, err := cli.ImagePull(pullCtx, ref, client.ImagePullOptions{})
	if err != nil {
		return client.ImageInspectResult{}, err
	}
	waitErr := resp.Wait(pullCtx)
	_ = resp.Close()
	if waitErr != nil {
		return client.ImageInspectResult{}, waitErr
	}
	return cli.ImageInspect(pullCtx, ref)
}

func shortDigest(sha string) string {
	if sha == "" {
		return ""
	}
	return shortSHA(sha)
}

// journal records phase before its step. Errors are returned for the
// caller to decide: the stop and the create need their entry, the other
// steps only log a failure.
func (p *PendingContainerUpdate) journal(phase string) error {
	p.entry.Phase = phase
	if p.target.Journal == nil {
		return nil
	}
	if err := p.target.Journal(p.entry); err != nil {
		if phase != JournalStopping {
			log.Printf("engine: update: %s: journalling %s: %v", p.target.Name, phase, err)
		}
		return err
	}
	return nil
}

// Failed returns the pending update's outcome as failed with err.
func (p *PendingContainerUpdate) Failed(err error) ContainerUpdateOutcome {
	p.done = true
	out := p.outcome
	out.Status, out.Error = UpdateFailed, err.Error()
	out.ContainerDown = p.stopped
	return out
}

// Stop stops the container before its replacement. It refuses once ctx is
// cancelled or abort is done, and journals the stop first; the stop itself
// is detached from the run's cancellation and bounded. When abort ends (the
// daemon shutting down) during the stop, the stop is cut to
// updateShutdownStopSeconds and the container started again. If a stop
// fails but the container went down anyway, it is started again, so a
// failed stop never leaves it down.
func (p *PendingContainerUpdate) Stop(ctx, abort context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("not stopping %s: the Backup Run was cancelled: %w", p.target.Name, err)
	}
	if abort.Err() != nil {
		return fmt.Errorf("not stopping %s: %w", p.target.Name, errUpdateShuttingDown)
	}
	if err := p.journal(JournalStopping); err != nil {
		return fmt.Errorf("not stopping %s: recording the update: %w", p.target.Name, err)
	}
	opts := withOwnStopTimeout(client.ContainerStopOptions{Timeout: StopTimeoutOption(p.target.StopTimeoutSeconds)}, ownStopTimeout(p.inspect.Config))
	sctx, cancel := detachedStopCtx(ctx, opts.Timeout)
	defer cancel()
	stopped := context.AfterFunc(abort, cancel)
	defer stopped()
	_, err := p.cli.ContainerStop(sctx, p.inspect.ID, opts)
	if err != nil && abort.Err() != nil {
		// Shutting down: cut the stop short, then start it again below.
		short := updateShutdownStopSeconds
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(short)*time.Second+updateShutdownStepTimeout)
		_, _ = p.cli.ContainerStop(cctx, p.inspect.ID, client.ContainerStopOptions{Timeout: &short})
		ccancel()
		err = errors.Join(err, errUpdateShuttingDown)
	}
	if err != nil {
		err = fmt.Errorf("stopping %s: %w", p.target.Name, err)
		h := &ContainerHandler{cli: p.cli}
		if h.stoppedDespiteError(ctx, p.inspect.ID) {
			if startErr := p.startOriginal(ctx); startErr != nil {
				p.stopped = true
				return errors.Join(err, startErr)
			}
		}
		return err
	}
	p.stopped = true
	return nil
}

// startOriginal starts the original container, trying twice.
func (p *PendingContainerUpdate) startOriginal(abort context.Context) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(updateRetryDelay)
		}
		sctx, cancel := stepCtx(abort)
		_, err = p.cli.ContainerStart(sctx, p.inspect.ID, client.ContainerStartOptions{})
		cancel()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("starting %s: %w", p.target.Name, err)
}

// Abandon starts the original container again when it was stopped for an
// update that will not happen, and returns a skipped outcome with reason
// (failed, with ContainerDown, when it cannot be started). It runs at most
// once and never after Replace.
func (p *PendingContainerUpdate) Abandon(ctx context.Context, reason string) ContainerUpdateOutcome {
	out := p.outcome
	out.Status, out.Reason, out.Warning = UpdateSkipped, reason, true
	if p.done {
		return out
	}
	p.done = true
	if p.stopped {
		if err := p.startOriginal(ctx); err != nil {
			out.Status, out.ContainerDown = UpdateFailed, true
			out.Error = fmt.Sprintf("%s; starting it again failed: %v", reason, err)
		}
	}
	return out
}

// Replace swaps the stopped container for one on the pulled image and
// verifies it; on any failure it rolls back to the original. The run's
// cancellation does not reach it; abort (the daemon shutting down) ends the
// health check and rolls back within shortened bounds. A Hold is started
// again.
func (p *PendingContainerUpdate) Replace(abort context.Context) ContainerUpdateOutcome {
	if p.hold {
		return p.Abandon(abort, "held while its Container Group was updated")
	}
	if p.done {
		return p.outcome
	}
	p.done = true
	name := p.target.Name

	_ = p.journal(JournalRenaming)
	rctx, cancel := stepCtx(abort)
	_, err := p.cli.ContainerRename(rctx, p.inspect.ID, client.ContainerRenameOptions{NewName: p.entry.RollbackName})
	cancel()
	if err != nil {
		out := p.outcome
		out.Status, out.Error = UpdateFailed, fmt.Sprintf("renaming the container aside: %v; it was left on the old image", err)
		if startErr := p.startOriginal(abort); startErr != nil {
			out.Error += fmt.Sprintf("; starting it again failed: %v", startErr)
			out.ContainerDown = true
		}
		return out
	}

	// A replacement the journal does not know of could not be removed by
	// the repair after a crash, so the update stops here when the create
	// step cannot be recorded.
	if err := p.journal(JournalCreating); err != nil {
		out := p.rollback(abort, "", fmt.Errorf("recording the update before creating the replacement: %w", err))
		if out.Status == UpdateRolledBack {
			// Not the new image's fault: do not skip its digest later.
			out.Status = UpdateFailed
		}
		return out
	}
	newID, baseline, err := p.createAndStart(abort)
	if err == nil {
		if herr := verifyUpdatedContainer(abort, p.cli, newID, baseline, p.target.HealthObserve); herr != nil {
			err = fmt.Errorf("health check failed: %w", herr)
		}
	}
	if err != nil {
		// Docker stops containers during a shutdown too, so any failure then
		// may be the shutdown's and not the image's.
		interrupted := abort.Err() != nil
		out := p.rollback(abort, newID, err)
		out.Interrupted = interrupted
		return out
	}

	_ = p.journal(JournalVerified)
	out := p.outcome
	out.Status = UpdateUpdated
	out.RetainedImageID = p.inspect.Image
	rmCtx, cancel := stepCtx(abort)
	defer cancel()
	if _, err := p.cli.ContainerRemove(rmCtx, p.inspect.ID, client.ContainerRemoveOptions{}); err != nil {
		log.Printf("engine: update: %s: could not remove the replaced container %s: %v", name, p.entry.RollbackName, err)
	}
	if prev := p.target.RetainedImageID; prev != "" && prev != p.inspect.Image && prev != p.outcome.NewImageID {
		if removeImage(rmCtx, p.cli, prev) {
			out.RemovedImageID = prev
		}
	}
	recordUnraidUpdateStatus(p.imageRef, p.entry.NewDigest, p.entry.NewDigest)
	return out
}

// removeImage removes an image Vault kept, best effort: an image another
// container (or tag) still uses stays.
func removeImage(ctx context.Context, cli updateDockerClient, imageID string) bool {
	if _, err := cli.ImageRemove(ctx, imageID, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
		if !cerrdefs.IsConflict(err) && !cerrdefs.IsNotFound(err) {
			log.Printf("engine: update: could not remove the kept image %s: %v", ShortID(imageID), err)
		}
		return false
	}
	return true
}

// createAndStart creates the replacement under the original name, connects
// its other networks and starts it, checking it runs the pulled image. It
// returns the new ID and its restart count before the start.
func (p *PendingContainerUpdate) createAndStart(abort context.Context) (string, int, error) {
	opts, extra := updateCreateOptions(p.inspect, p.imageCfg, p.imageRef, p.target.Name)
	// Mark the replacement as this update's, so a repair removes it and
	// nothing else (R2-1).
	labels := maps.Clone(opts.Config.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[UpdateOwnerLabel] = p.inspect.ID
	opts.Config.Labels = labels
	cctx, cancel := stepCtx(abort)
	defer cancel()
	created, err := p.cli.ContainerCreate(cctx, opts)
	if err != nil {
		return "", 0, fmt.Errorf("creating the updated container: %w", err)
	}
	p.entry.NewID = created.ID
	_ = p.journal(JournalStarting)
	for _, netName := range slices.Sorted(maps.Keys(extra)) {
		if _, err := p.cli.NetworkConnect(cctx, netName, client.NetworkConnectOptions{Container: created.ID, EndpointConfig: extra[netName]}); err != nil {
			return created.ID, 0, fmt.Errorf("connecting the updated container to network %s: %w", netName, err)
		}
	}
	got, err := p.cli.ContainerInspect(cctx, created.ID, client.ContainerInspectOptions{})
	if err != nil {
		return created.ID, 0, fmt.Errorf("inspecting the updated container: %w", err)
	}
	if got.Container.Image != p.outcome.NewImageID {
		return created.ID, 0, fmt.Errorf("the tag %s moved to another image during the update", p.imageRef)
	}
	if abort.Err() != nil {
		return created.ID, 0, errUpdateShuttingDown
	}
	if _, err := p.cli.ContainerStart(cctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return created.ID, 0, fmt.Errorf("starting the updated container: %w", err)
	}
	return created.ID, got.Container.RestartCount, nil
}

// rollback removes the replacement (when one was created), puts the original
// container back under its name and starts it on its old image.
func (p *PendingContainerUpdate) rollback(abort context.Context, newID string, cause error) ContainerUpdateOutcome {
	name := p.target.Name
	out := p.outcome
	out.Status, out.Error = UpdateRolledBack, cause.Error()
	_ = p.journal(JournalRollingBack)
	if newID != "" {
		if err := retryStep(abort, func(ctx context.Context) error {
			_, err := p.cli.ContainerRemove(ctx, newID, client.ContainerRemoveOptions{Force: true})
			if cerrdefs.IsNotFound(err) {
				return nil
			}
			return err
		}); err != nil {
			out.Status, out.ContainerDown = UpdateFailed, true
			out.Error = fmt.Sprintf("%v; removing the broken container failed: %v; the original is stopped as %s", cause, err, p.entry.RollbackName)
			return out
		}
	}
	renamed := true
	if err := retryStep(abort, func(ctx context.Context) error {
		_, err := p.cli.ContainerRename(ctx, p.inspect.ID, client.ContainerRenameOptions{NewName: name})
		return err
	}); err != nil {
		renamed = false
		out.Status = UpdateFailed
		out.Error = fmt.Sprintf("%v; renaming the original back failed: %v; it runs as %s", cause, err, p.entry.RollbackName)
	}
	if err := p.startOriginal(abort); err != nil {
		out.Status, out.ContainerDown = UpdateFailed, true
		out.Error = fmt.Sprintf("%v; starting the original again failed: %v", cause, err)
		return out
	}
	if renamed {
		recordUnraidUpdateStatus(p.imageRef, p.entry.OldDigest, p.entry.NewDigest)
	}
	return out
}

// retryStep runs fn twice at most, each attempt bounded by stepCtx.
func retryStep(abort context.Context, fn func(context.Context) error) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(updateRetryDelay)
		}
		ctx, cancel := stepCtx(abort)
		err = fn(ctx)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

// updateCreateOptions builds the replacement's create options from the
// running container: its whole host configuration, and its container
// configuration minus what came from the old image (environment, labels,
// volumes, ports, entrypoint, command, working directory, user, health
// check), so the new image's own defaults apply. The primary network
// endpoint goes into create; the others are returned to connect before the
// start. Operational endpoint data (IDs, addresses Docker assigned) is
// dropped; configured addresses, aliases, links and MACs are kept.
func updateCreateOptions(c container.InspectResponse, img *dockerspec.DockerOCIImageConfig, ref, name string) (client.ContainerCreateOptions, map[string]*network.EndpointSettings) {
	cfg := *c.Config
	cfg.Image = ref
	hc := *c.HostConfig
	if img == nil {
		img = &dockerspec.DockerOCIImageConfig{}
	}
	if cfg.Hostname == ShortID(c.ID) || hc.NetworkMode.IsContainer() {
		cfg.Hostname = ""
	}
	if hc.NetworkMode.IsContainer() {
		cfg.Domainname = ""
	}
	if cfg.WorkingDir == img.WorkingDir {
		cfg.WorkingDir = ""
	}
	if cfg.User == img.User {
		cfg.User = ""
	}
	if cfg.StopSignal == img.StopSignal {
		cfg.StopSignal = ""
	}
	if slices.Equal(cfg.Entrypoint, img.Entrypoint) {
		cfg.Entrypoint = nil
		if slices.Equal(cfg.Cmd, img.Cmd) {
			cfg.Cmd = nil
		}
	}
	if slices.Equal(cfg.Shell, img.Shell) {
		cfg.Shell = nil
	}
	cfg.OnBuild = nil
	if healthFromImage(cfg.Healthcheck, img.Healthcheck) {
		cfg.Healthcheck = nil
	}
	cfg.Env = slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return slices.Contains(img.Env, e) })
	cfg.Labels = subtractMap(cfg.Labels, img.Labels)
	cfg.Volumes = subtractSet(cfg.Volumes, img.Volumes)
	if len(cfg.ExposedPorts) > 0 {
		ports := network.PortSet{}
		for p := range cfg.ExposedPorts {
			if _, fromImage := img.ExposedPorts[p.String()]; !fromImage {
				ports[p] = struct{}{}
			}
		}
		for p := range hc.PortBindings {
			ports[p] = struct{}{}
		}
		cfg.ExposedPorts = ports
	}

	// Anonymous volumes are mounted again by name, so their data stays
	// with the container instead of a fresh empty volume.
	covered := map[string]bool{}
	for _, b := range hc.Binds {
		if parts := strings.Split(b, ":"); len(parts) >= 2 {
			covered[parts[1]] = true
		}
	}
	hc.Mounts = slices.Clone(hc.Mounts)
	for _, m := range hc.Mounts {
		covered[m.Target] = true
	}
	for _, m := range c.Mounts {
		if m.Type == mount.TypeVolume && isHex64(m.Name) && !covered[m.Destination] {
			hc.Mounts = append(hc.Mounts, mount.Mount{Type: mount.TypeVolume, Source: m.Name, Target: m.Destination, ReadOnly: !m.RW && m.Mode == "ro"})
		}
	}

	primary := string(hc.NetworkMode)
	if hc.NetworkMode.IsDefault() || primary == "" {
		primary = network.NetworkBridge
	}
	netCfg := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
	extra := map[string]*network.EndpointSettings{}
	if !hc.NetworkMode.IsHost() && !hc.NetworkMode.IsNone() && !hc.NetworkMode.IsContainer() && c.NetworkSettings != nil {
		for netName, ep := range c.NetworkSettings.Networks {
			if ep == nil {
				continue
			}
			settings := configuredEndpoint(ep, c.ID)
			if netName == primary {
				netCfg.EndpointsConfig[netName] = settings
			} else {
				extra[netName] = settings
			}
		}
	}
	return client.ContainerCreateOptions{Config: &cfg, HostConfig: &hc, NetworkingConfig: netCfg, Name: name}, extra
}

// configuredEndpoint keeps the configurable part of an endpoint.
func configuredEndpoint(ep *network.EndpointSettings, containerID string) *network.EndpointSettings {
	short := ShortID(containerID)
	out := &network.EndpointSettings{
		Links:      slices.Clone(ep.Links),
		DriverOpts: maps.Clone(ep.DriverOpts),
		GwPriority: ep.GwPriority,
		MacAddress: ep.MacAddress,
		Aliases: slices.DeleteFunc(slices.Clone(ep.Aliases), func(a string) bool {
			return a == short || a == containerID
		}),
	}
	if ep.IPAMConfig != nil {
		ipam := *ep.IPAMConfig
		out.IPAMConfig = &ipam
	}
	return out
}

func healthFromImage(c *container.HealthConfig, img *dockerspec.HealthcheckConfig) bool {
	if c == nil || img == nil {
		return false
	}
	return slices.Equal(c.Test, img.Test) && c.Interval == img.Interval && c.Timeout == img.Timeout &&
		c.StartPeriod == img.StartPeriod && c.Retries == img.Retries
}

func subtractMap(m, img map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		if iv, ok := img[k]; ok && iv == v {
			continue
		}
		out[k] = v
	}
	return out
}

func subtractSet(m, img map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for k := range m {
		if _, ok := img[k]; !ok {
			out[k] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
