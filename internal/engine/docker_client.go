package engine

import (
	"context"
	"io"

	"github.com/moby/moby/client"
)

// dockerClient is the narrow subset of the moby APIClient surface that the
// engine package consumes. Defined here so tests can supply a mock without
// having to satisfy the full *client.Client struct. The concrete moby
// *client.Client satisfies this interface implicitly (compile-time checked
// by the var-blank assertion below).
//
// Keep this list trimmed to the methods actually called in container.go /
// unraid_docker.go. Adding here is fine when a new call site lands, but
// removing requires a sweep to make sure no other call path depends on it.
type dockerClient interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerInspect(ctx context.Context, container string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, container string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerStop(ctx context.Context, container string, options client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(ctx context.Context, container string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	// ContainerStatPath: checks that the path below holds no link (#1096).
	ContainerStatPath(ctx context.Context, container string, options client.ContainerStatPathOptions) (client.ContainerStatPathResult, error)
	// CopyToContainer: a restore places a Redis or Valkey snapshot into a
	// container whose data directory no mount holds (#1096).
	CopyToContainer(ctx context.Context, container string, options client.CopyToContainerOptions) (client.CopyToContainerResult, error)
	ContainerStats(ctx context.Context, container string, options client.ContainerStatsOptions) (client.ContainerStatsResult, error)
	// ContainerLogs: Restore Drills (#794) read the tail of a throwaway
	// database container's log when it fails.
	ContainerLogs(ctx context.Context, container string, options client.ContainerLogsOptions) (client.ContainerLogsResult, error)

	// Exec: used by the database-dump path to run pg_dumpall/mysqldump inside
	// a running container and stream the dump out.
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)

	// Networks: a Restore Drill into a Drill Target (#856) detaches the
	// target from every network and reattaches it with its saved settings.
	NetworkConnect(ctx context.Context, networkID string, options client.NetworkConnectOptions) (client.NetworkConnectResult, error)
	// NetworkList: a restore checks that the networks a container needs exist
	// (#1004).
	NetworkList(ctx context.Context, options client.NetworkListOptions) (client.NetworkListResult, error)
	NetworkDisconnect(ctx context.Context, networkID string, options client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error)

	ImageInspect(ctx context.Context, image string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImageSave(ctx context.Context, images []string, opts ...client.ImageSaveOption) (client.ImageSaveResult, error)
	ImageLoad(ctx context.Context, input io.Reader, opts ...client.ImageLoadOption) (client.ImageLoadResult, error)
	ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (client.ImagePullResponse, error)
	ImageTag(ctx context.Context, options client.ImageTagOptions) (client.ImageTagResult, error)
}

// Compile-time guard: the real moby client must satisfy our narrow seam.
// If moby drops or changes one of these signatures, this assertion catches
// it at build time instead of leaving the runtime call site to panic.
var _ dockerClient = (*client.Client)(nil)
