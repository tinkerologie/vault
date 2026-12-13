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
// After a Backup Run has backed up a container, Vault may pull its image tag
// and, when the pull brings a different image, replace the container with
// one created from the same configuration on the new image. The original
// container is never removed until the new one has passed its health check:
// it is stopped and renamed aside, so a failed create, start or health check
// puts it back under its own name and starts it again, on the image it ran
// before (which it still references, so Docker keeps it). Every step after
// the stop is detached from the run's cancellation and bounded, so a
// cancelled run never leaves a container removed or renamed.

// Update outcomes recorded per container item.
const (
	UpdateUpdated    = "updated"
	UpdateUpToDate   = "up_to_date"
	UpdateSkipped    = "skipped"
	UpdateRolledBack = "rolled_back"
	UpdateFailed     = "failed"
)

// rollbackSuffix names the original container while its replacement is
// checked. Docker names allow [a-zA-Z0-9][a-zA-Z0-9_.-]*.
const rollbackSuffix = "-vault-rollback"

// composeProjectLabel marks a container Docker Compose manages.
const composeProjectLabel = "com.docker.compose.project"

// Bounds of one container's update. Vars so tests can shorten them.
var (
	updatePullTimeout   = 2 * time.Minute
	updateStepTimeout   = time.Minute
	updateHealthTimeout = 2 * time.Minute
	// updateHealthSettle is how long a container without a HEALTHCHECK must
	// stay running, without restarting, before the new image counts as good.
	updateHealthSettle = 15 * time.Second
)

// ContainerUpdateTarget is a container the runner asks to update: the ID it
// backed up and the name it runs under.
type ContainerUpdateTarget struct {
	ID   string
	Name string
	// StopTimeoutSeconds is the graceful stop timeout; 0 means Docker's.
	StopTimeoutSeconds int
}

// ContainerUpdateOutcome is what one container's update did.
type ContainerUpdateOutcome struct {
	Status string
	// Reason explains a skip.
	Reason string
	// Warning marks a skip the operator should look at (the registry could
	// not be reached, Docker could not be asked); other skips are
	// informational.
	Warning bool
	// Error explains a rollback or failure.
	Error string
	// OldDigest and NewDigest are short sha256 digests for display.
	OldDigest, NewDigest string
	// OldImageID and NewImageID are Docker image IDs.
	OldImageID, NewImageID string
	// ImageRemoved reports that the replaced image was removed.
	ImageRemoved bool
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

// PendingContainerUpdate is a container whose tag now names a newer image.
// The runner stops it (Stop), then replaces it (Replace); Abandon undoes a
// stop that is not followed by a replacement.
type PendingContainerUpdate struct {
	cli      updateDockerClient
	target   ContainerUpdateTarget
	inspect  container.InspectResponse
	imageRef string
	imageCfg *dockerspec.DockerOCIImageConfig
	outcome  ContainerUpdateOutcome
	stopped  bool
	done     bool
}

func rollbackName(name string) string { return name + rollbackSuffix }

func skipped(reason string, warning bool) ContainerUpdateOutcome {
	return ContainerUpdateOutcome{Status: UpdateSkipped, Reason: reason, Warning: warning}
}

func stepCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), updateStepTimeout)
}

// PrepareContainerUpdate checks whether a container may be updated and pulls
// its tag. It returns a pending update when the pull brought a different
// image; otherwise nil and the final outcome (skipped or up to date).
// Nothing is stopped or changed here, so it honours cancellation.
func (h *ContainerHandler) PrepareContainerUpdate(ctx context.Context, t ContainerUpdateTarget) (*PendingContainerUpdate, ContainerUpdateOutcome) {
	cli, ok := h.cli.(updateDockerClient)
	if !ok {
		return nil, skipped("the Docker client cannot recreate containers", true)
	}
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
	if strings.TrimPrefix(c.Name, "/") != t.Name {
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
	if reason, warn := h.blockedByOtherContainers(inspectCtx, cli, c); reason != "" {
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

	newImg, err := pullImage(ctx, cli, c.Config.Image)
	if err != nil {
		return nil, skipped(fmt.Sprintf("could not pull %s: %v", c.Config.Image, err), true)
	}
	out := ContainerUpdateOutcome{
		OldImageID: c.Image, NewImageID: newImg.ID,
		OldDigest: shortDigest(lastRepoDigestSHA(oldImg.RepoDigests)),
		NewDigest: shortDigest(lastRepoDigestSHA(newImg.RepoDigests)),
	}
	if newImg.ID == c.Image {
		out.Status = UpdateUpToDate
		sha := lastRepoDigestSHA(newImg.RepoDigests)
		recordUnraidUpdateStatus(c.Config.Image, sha, sha)
		return nil, out
	}
	return &PendingContainerUpdate{cli: cli, target: t, inspect: c, imageRef: c.Config.Image,
		imageCfg: oldImg.Config, outcome: out}, out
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
// network when its ID changes. It also refuses when a container left by an
// earlier, interrupted update still holds the rollback name.
func (h *ContainerHandler) blockedByOtherContainers(ctx context.Context, cli updateDockerClient, c container.InspectResponse) (string, bool) {
	name := strings.TrimPrefix(c.Name, "/")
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
		if otherName == rollbackName(name) {
			return fmt.Sprintf("a container named %s from an earlier update is still present; remove or rename it", otherName), true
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

// Outcome returns the outcome recorded so far (digests and image IDs).
func (p *PendingContainerUpdate) Outcome() ContainerUpdateOutcome { return p.outcome }

// Failed returns the pending update's outcome as failed with err; nothing
// was changed.
func (p *PendingContainerUpdate) Failed(err error) ContainerUpdateOutcome {
	p.done = true
	out := p.outcome
	out.Status, out.Error = UpdateFailed, err.Error()
	return out
}

// Stop stops the container before its replacement. The stop is detached
// from cancellation and bounded; if it fails but the container went down
// anyway, it is started again, so a failed stop never leaves it down.
func (p *PendingContainerUpdate) Stop(ctx context.Context) error {
	opts := client.ContainerStopOptions{Timeout: StopTimeoutOption(p.target.StopTimeoutSeconds)}
	sctx, cancel := detachedStopCtx(ctx, opts.Timeout)
	defer cancel()
	if _, err := p.cli.ContainerStop(sctx, p.inspect.ID, opts); err != nil {
		err = fmt.Errorf("stopping %s for its update: %w", p.target.Name, err)
		h := &ContainerHandler{cli: p.cli}
		if h.stoppedDespiteError(ctx, p.inspect.ID) {
			if startErr := h.StartContainer(ctx, p.inspect.ID); startErr != nil {
				return errors.Join(err, startErr)
			}
		}
		return err
	}
	p.stopped = true
	return nil
}

// Abandon starts the original container again when it was stopped for an
// update that will not happen, and returns a skipped outcome with reason.
// It runs at most once and never after Replace.
func (p *PendingContainerUpdate) Abandon(ctx context.Context, reason string) ContainerUpdateOutcome {
	out := skipped(reason, true)
	if p.done {
		return out
	}
	p.done = true
	if p.stopped {
		h := &ContainerHandler{cli: p.cli}
		if err := h.StartContainer(ctx, p.inspect.ID); err != nil {
			return ContainerUpdateOutcome{Status: UpdateFailed, Error: fmt.Sprintf("%s; starting it again: %v", reason, err)}
		}
	}
	return out
}

// Replace swaps the stopped container for one on the pulled image and
// verifies it; on any failure it rolls back to the original. It runs to the
// end whatever happens to ctx: every step is detached and bounded.
func (p *PendingContainerUpdate) Replace(ctx context.Context) ContainerUpdateOutcome {
	if p.done {
		return p.outcome
	}
	p.done = true
	ctx = context.WithoutCancel(ctx)
	name := p.target.Name
	aside := rollbackName(name)

	rctx, cancel := stepCtx(ctx)
	_, err := p.cli.ContainerRename(rctx, p.inspect.ID, client.ContainerRenameOptions{NewName: aside})
	cancel()
	if err != nil {
		out := p.outcome
		out.Status, out.Error = UpdateFailed, fmt.Sprintf("renaming the container aside: %v; it was left on the old image", err)
		if startErr := (&ContainerHandler{cli: p.cli}).StartContainer(ctx, p.inspect.ID); startErr != nil {
			out.Error += fmt.Sprintf("; starting it again failed: %v", startErr)
		}
		return out
	}

	newID, err := p.createAndStart(ctx)
	if err == nil {
		res := waitForContainerHealth(ctx, p.cli, newID, name, updateHealthTimeout, updateHealthSettle)
		if res.Status != "healthy" && res.Status != "running" {
			err = fmt.Errorf("health check %s: %s", res.Status, res.Message)
		}
	}
	if err != nil {
		return p.rollback(ctx, newID, err)
	}

	out := p.outcome
	out.Status = UpdateUpdated
	rmCtx, cancel := stepCtx(ctx)
	defer cancel()
	if _, err := p.cli.ContainerRemove(rmCtx, p.inspect.ID, client.ContainerRemoveOptions{}); err != nil {
		log.Printf("engine: update: %s: could not remove the replaced container %s: %v", name, aside, err)
	} else {
		out.ImageRemoved = removeReplacedImage(rmCtx, p.cli, p.inspect.Image)
	}
	newImg, err := p.cli.ImageInspect(rmCtx, p.outcome.NewImageID)
	if err == nil {
		sha := lastRepoDigestSHA(newImg.RepoDigests)
		recordUnraidUpdateStatus(p.imageRef, sha, sha)
	}
	return out
}

// removeReplacedImage removes the image the container ran before, best
// effort: an image another container (or tag) still uses stays.
func removeReplacedImage(ctx context.Context, cli updateDockerClient, imageID string) bool {
	if _, err := cli.ImageRemove(ctx, imageID, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
		if !cerrdefs.IsConflict(err) {
			log.Printf("engine: update: could not remove the replaced image %s: %v", ShortID(imageID), err)
		}
		return false
	}
	return true
}

// createAndStart creates the replacement under the original name, connects
// its other networks and starts it, checking it runs the pulled image.
func (p *PendingContainerUpdate) createAndStart(ctx context.Context) (string, error) {
	opts, extra := updateCreateOptions(p.inspect, p.imageCfg, p.imageRef, p.target.Name)
	cctx, cancel := stepCtx(ctx)
	defer cancel()
	created, err := p.cli.ContainerCreate(cctx, opts)
	if err != nil {
		return "", fmt.Errorf("creating the updated container: %w", err)
	}
	for _, netName := range slices.Sorted(maps.Keys(extra)) {
		if _, err := p.cli.NetworkConnect(cctx, netName, client.NetworkConnectOptions{Container: created.ID, EndpointConfig: extra[netName]}); err != nil {
			return created.ID, fmt.Errorf("connecting the updated container to network %s: %w", netName, err)
		}
	}
	got, err := p.cli.ContainerInspect(cctx, created.ID, client.ContainerInspectOptions{})
	if err != nil {
		return created.ID, fmt.Errorf("inspecting the updated container: %w", err)
	}
	if got.Container.Image != p.outcome.NewImageID {
		return created.ID, fmt.Errorf("the tag %s moved to another image during the update", p.imageRef)
	}
	if _, err := p.cli.ContainerStart(cctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return created.ID, fmt.Errorf("starting the updated container: %w", err)
	}
	return created.ID, nil
}

// rollback removes the replacement (when one was created), puts the original
// container back under its name and starts it on its old image.
func (p *PendingContainerUpdate) rollback(ctx context.Context, newID string, cause error) ContainerUpdateOutcome {
	name := p.target.Name
	out := p.outcome
	out.Status, out.Error = UpdateRolledBack, cause.Error()
	rctx, cancel := stepCtx(ctx)
	defer cancel()
	if newID != "" {
		if _, err := p.cli.ContainerRemove(rctx, newID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			out.Status = UpdateFailed
			out.Error = fmt.Sprintf("%v; removing the broken container failed: %v; the original is stopped as %s", cause, err, rollbackName(name))
			return out
		}
	}
	renamed := true
	if _, err := p.cli.ContainerRename(rctx, p.inspect.ID, client.ContainerRenameOptions{NewName: name}); err != nil {
		renamed = false
		out.Status = UpdateFailed
		out.Error = fmt.Sprintf("%v; renaming the original back failed: %v; it runs as %s", cause, err, rollbackName(name))
	}
	if err := (&ContainerHandler{cli: p.cli}).StartContainer(ctx, p.inspect.ID); err != nil {
		out.Status = UpdateFailed
		out.Error = fmt.Sprintf("%v; starting the original again failed: %v", cause, err)
		return out
	}
	if renamed {
		newImg, err := p.cli.ImageInspect(rctx, p.outcome.NewImageID)
		oldImg, oldErr := p.cli.ImageInspect(rctx, p.inspect.Image)
		if err == nil && oldErr == nil {
			recordUnraidUpdateStatus(p.imageRef, lastRepoDigestSHA(oldImg.RepoDigests), lastRepoDigestSHA(newImg.RepoDigests))
		}
	}
	return out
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
