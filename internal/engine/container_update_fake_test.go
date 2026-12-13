package engine

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	cerrdefs "github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// updateDaemon801 is an in-memory Docker daemon for the post-backup
// auto-update (#801). It keeps containers, images and tags as state, so the
// tests assert what is running under each name afterwards rather than which
// calls were made. Its responses follow the Docker Engine API: inspect by ID
// or name, names carry a leading "/", rename fails when the name is taken,
// create resolves the tag at create time, a running container cannot be
// removed without Force, and an image a container uses cannot be removed
// (409 conflict).
type updateDaemon801 struct {
	mockDockerClient

	mu         sync.Mutex
	containers map[string]*fakeContainer801
	images     map[string]*imagetypes.InspectResponse
	tags       map[string]string // reference -> image ID
	// registry maps a pulled reference to the image the pull lands on.
	registry map[string]*imagetypes.InspectResponse
	seq      int
	calls    []string

	pullErr       error
	createErr     error
	stopErr       error
	renameErr     func(newName string) error
	startErr      func(c *fakeContainer801) error
	connectErr    error
	listErr       error
	removeImgErr  error
	afterStart    func(c *fakeContainer801) // sets the state a started container reports
	lastCreate    client.ContainerCreateOptions
	connected     map[string]*network.EndpointSettings
	removedImages []string
	pullCtxErr    error
	beforeCreate  func() // runs with the lock held, before the tag is resolved
	regErr        error  // the registry's answer to a HEAD
	inspectErr    func(ref string) error
	stopHook      func(ctx context.Context, opts client.ContainerStopOptions) error // runs unlocked, before the stop
	removeErr     func(ref string) error
}

// ManifestDigest is the registry's HEAD: the digest the tag names there.
func (d *updateDaemon801) ManifestDigest(_ context.Context, ref string) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("head %s", ref)
	if d.regErr != nil {
		return "", "lscr.io", d.regErr
	}
	img, ok := d.registry[ref]
	if !ok {
		return "", "lscr.io", ErrRegistryUnauthorized
	}
	return lastRepoDigestSHA(img.RepoDigests), "lscr.io", nil
}

type fakeContainer801 struct {
	inspect containertypes.InspectResponse
}

func (c *fakeContainer801) name() string { return strings.TrimPrefix(c.inspect.Name, "/") }

func newUpdateDaemon801() *updateDaemon801 {
	return &updateDaemon801{
		containers: map[string]*fakeContainer801{},
		images:     map[string]*imagetypes.InspectResponse{},
		tags:       map[string]string{},
		registry:   map[string]*imagetypes.InspectResponse{},
		connected:  map[string]*network.EndpointSettings{},
	}
}

func (d *updateDaemon801) addImage(id string, tags, digests []string, cfg ocispec.ImageConfig) *imagetypes.InspectResponse {
	img := &imagetypes.InspectResponse{ID: id, RepoTags: tags, RepoDigests: digests,
		Config: &dockerspec.DockerOCIImageConfig{ImageConfig: cfg}}
	d.images[id] = img
	for _, t := range tags {
		d.tags[t] = id
	}
	return img
}

func (d *updateDaemon801) addContainer(inspect containertypes.InspectResponse) *fakeContainer801 {
	c := &fakeContainer801{inspect: inspect}
	d.containers[inspect.ID] = c
	return c
}

func (d *updateDaemon801) call(format string, args ...any) {
	d.calls = append(d.calls, fmt.Sprintf(format, args...))
}

func (d *updateDaemon801) find(ref string) *fakeContainer801 {
	if c, ok := d.containers[ref]; ok {
		return c
	}
	for _, c := range d.containers {
		if c.name() == strings.TrimPrefix(ref, "/") {
			return c
		}
	}
	return nil
}

// byName returns the container now holding name, or nil.
func (d *updateDaemon801) byName(name string) *fakeContainer801 {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.containers {
		if c.name() == name {
			return c
		}
	}
	return nil
}

func notFound801(what string) error {
	return fmt.Errorf("No such %s: %w", what, cerrdefs.ErrNotFound)
}

func (d *updateDaemon801) ContainerInspect(_ context.Context, ref string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inspectErr != nil {
		if err := d.inspectErr(ref); err != nil {
			return client.ContainerInspectResult{}, err
		}
	}
	c := d.find(ref)
	if c == nil {
		return client.ContainerInspectResult{}, notFound801("container: " + ref)
	}
	out := c.inspect
	st := *c.inspect.State
	out.State = &st
	return client.ContainerInspectResult{Container: out}, nil
}

func (d *updateDaemon801) ContainerList(_ context.Context, opts client.ContainerListOptions) (client.ContainerListResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return client.ContainerListResult{}, d.listErr
	}
	var out client.ContainerListResult
	for _, c := range d.containers {
		if !opts.All && !c.inspect.State.Running {
			continue
		}
		s := containertypes.Summary{ID: c.inspect.ID, Names: []string{c.inspect.Name}, Image: c.inspect.Config.Image, ImageID: c.inspect.Image}
		s.HostConfig.NetworkMode = string(c.inspect.HostConfig.NetworkMode)
		out.Items = append(out.Items, s)
	}
	return out, nil
}

func (d *updateDaemon801) ContainerStop(ctx context.Context, ref string, opts client.ContainerStopOptions) (client.ContainerStopResult, error) {
	if d.stopHook != nil {
		if err := d.stopHook(ctx, opts); err != nil {
			return client.ContainerStopResult{}, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("stop %s", ref)
	if d.stopErr != nil {
		return client.ContainerStopResult{}, d.stopErr
	}
	c := d.find(ref)
	if c == nil {
		return client.ContainerStopResult{}, notFound801("container: " + ref)
	}
	c.inspect.State.Running = false
	c.inspect.State.Status = "exited"
	return client.ContainerStopResult{}, nil
}

func (d *updateDaemon801) ContainerStart(_ context.Context, ref string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.find(ref)
	if c == nil {
		return client.ContainerStartResult{}, notFound801("container: " + ref)
	}
	d.call("start %s(%s)", c.name(), c.inspect.Image)
	if d.startErr != nil {
		if err := d.startErr(c); err != nil {
			return client.ContainerStartResult{}, err
		}
	}
	c.inspect.State.Running = true
	c.inspect.State.Status = "running"
	if d.afterStart != nil {
		d.afterStart(c)
	}
	return client.ContainerStartResult{}, nil
}

func (d *updateDaemon801) ContainerRename(_ context.Context, ref string, opts client.ContainerRenameOptions) (client.ContainerRenameResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("rename %s -> %s", ref, opts.NewName)
	if d.renameErr != nil {
		if err := d.renameErr(opts.NewName); err != nil {
			return client.ContainerRenameResult{}, err
		}
	}
	c := d.find(ref)
	if c == nil {
		return client.ContainerRenameResult{}, notFound801("container: " + ref)
	}
	if other := d.find(opts.NewName); other != nil {
		return client.ContainerRenameResult{}, fmt.Errorf("conflict: name %s in use: %w", opts.NewName, cerrdefs.ErrConflict)
	}
	c.inspect.Name = "/" + opts.NewName
	return client.ContainerRenameResult{}, nil
}

func (d *updateDaemon801) ContainerCreate(_ context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("create %s", opts.Name)
	d.lastCreate = opts
	if d.createErr != nil {
		return client.ContainerCreateResult{}, d.createErr
	}
	if d.beforeCreate != nil {
		d.beforeCreate()
	}
	if d.find(opts.Name) != nil {
		return client.ContainerCreateResult{}, fmt.Errorf("conflict: name %s in use: %w", opts.Name, cerrdefs.ErrConflict)
	}
	imageID, ok := d.tags[opts.Config.Image]
	if !ok {
		return client.ContainerCreateResult{}, notFound801("image: " + opts.Config.Image)
	}
	d.seq++
	id := fmt.Sprintf("new%061d", d.seq)
	cfg := *opts.Config
	hc := *opts.HostConfig
	nets := map[string]*network.EndpointSettings{}
	if opts.NetworkingConfig != nil {
		maps.Copy(nets, opts.NetworkingConfig.EndpointsConfig)
	}
	d.containers[id] = &fakeContainer801{inspect: containertypes.InspectResponse{
		ID: id, Name: "/" + opts.Name, Image: imageID, Config: &cfg, HostConfig: &hc,
		State:           &containertypes.State{Status: "created"},
		NetworkSettings: &containertypes.NetworkSettings{Networks: nets},
	}}
	return client.ContainerCreateResult{ID: id}, nil
}

func (d *updateDaemon801) ContainerRemove(_ context.Context, ref string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.find(ref)
	if c == nil {
		return client.ContainerRemoveResult{}, notFound801("container: " + ref)
	}
	d.call("remove %s", c.name())
	if d.removeErr != nil {
		if err := d.removeErr(ref); err != nil {
			return client.ContainerRemoveResult{}, err
		}
	}
	if c.inspect.State.Running && !opts.Force {
		return client.ContainerRemoveResult{}, fmt.Errorf("cannot remove a running container: %w", cerrdefs.ErrConflict)
	}
	if opts.RemoveVolumes {
		return client.ContainerRemoveResult{}, fmt.Errorf("the update must never remove volumes")
	}
	delete(d.containers, c.inspect.ID)
	return client.ContainerRemoveResult{}, nil
}

func (d *updateDaemon801) NetworkConnect(_ context.Context, networkID string, opts client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.connectErr != nil {
		return client.NetworkConnectResult{}, d.connectErr
	}
	d.connected[networkID] = opts.EndpointConfig
	if c := d.find(opts.Container); c != nil {
		c.inspect.NetworkSettings.Networks[networkID] = opts.EndpointConfig
	}
	return client.NetworkConnectResult{}, nil
}

func (d *updateDaemon801) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if img, ok := d.images[ref]; ok {
		return client.ImageInspectResult{InspectResponse: *img}, nil
	}
	if id, ok := d.tags[ref]; ok {
		return client.ImageInspectResult{InspectResponse: *d.images[id]}, nil
	}
	return client.ImageInspectResult{}, notFound801("image: " + ref)
}

func (d *updateDaemon801) ImagePull(ctx context.Context, ref string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("pull %s", ref)
	if _, ok := ctx.Deadline(); !ok {
		return nil, fmt.Errorf("the pull must be bounded")
	}
	d.pullCtxErr = ctx.Err()
	if d.pullErr != nil {
		return nil, d.pullErr
	}
	if img, ok := d.registry[ref]; ok {
		if old, had := d.tags[ref]; had && old != img.ID {
			// The tag moves; the old image keeps its digests but loses the tag.
			oldImg := d.images[old]
			oldImg.RepoTags = slices.DeleteFunc(slices.Clone(oldImg.RepoTags), func(t string) bool { return t == ref })
		}
		cp := *img
		d.images[img.ID] = &cp
		d.tags[ref] = img.ID
	}
	return &fakePullResponse{Reader: strings.NewReader(`{"status":"done"}`)}, nil
}

func (d *updateDaemon801) ImageRemove(_ context.Context, id string, _ client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.call("rmi %s", id)
	if d.removeImgErr != nil {
		return client.ImageRemoveResult{}, d.removeImgErr
	}
	for _, c := range d.containers {
		if c.inspect.Image == id {
			return client.ImageRemoveResult{}, fmt.Errorf("image is being used by running container %s: %w", c.inspect.ID, cerrdefs.ErrConflict)
		}
	}
	delete(d.images, id)
	d.removedImages = append(d.removedImages, id)
	return client.ImageRemoveResult{}, nil
}

var _ updateDockerClient = (*updateDaemon801)(nil)

// unused by the update; kept loud.
func (d *updateDaemon801) ImageLoad(context.Context, io.Reader, ...client.ImageLoadOption) (client.ImageLoadResult, error) {
	return nil, fmt.Errorf("updateDaemon801: ImageLoad not expected")
}
