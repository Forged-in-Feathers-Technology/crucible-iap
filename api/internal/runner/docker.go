// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"context"
	"io"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/ponack/crucible-iap/internal/config"
)

// DockerAPI is the Docker surface needed to execute and supervise a run.
type DockerAPI interface {
	imageAPI
	Ping(context.Context) (types.Ping, error)
	NetworkList(context.Context, network.ListOptions) ([]network.Summary, error)
	ContainerCreate(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig, *ocispec.Platform, string) (container.CreateResponse, error)
	ContainerInspect(context.Context, string) (container.InspectResponse, error)
	ContainerStart(context.Context, string, container.StartOptions) error
	ContainerStop(context.Context, string, container.StopOptions) error
	ContainerRemove(context.Context, string, container.RemoveOptions) error
	ContainerLogs(context.Context, string, container.LogsOptions) (io.ReadCloser, error)
	ContainerWait(context.Context, string, container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
}

var _ DockerAPI = (*client.Client)(nil)

// NewWithDocker constructs a runner without network checks or background pulls.
func NewWithDocker(api DockerAPI, cfg *config.Config) *Runner {
	return &Runner{docker: api, cfg: cfg, images: api, now: time.Now}
}
