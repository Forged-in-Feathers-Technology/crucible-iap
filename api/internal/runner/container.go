// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
)

const (
	// RunIDLabel identifies the full run owning a container, including name collisions.
	RunIDLabel = "io.crucible.run-id"
	// RunTypeLabel distinguishes a run's planning and apply containers.
	RunTypeLabel = "io.crucible.run-type"
)

// ErrContainerRunning reports an earlier live container owned by the same run.
var ErrContainerRunning = errors.New("earlier run container is still running")

func (r *Runner) prepareContainer(ctx context.Context, name, runID string, out io.Writer) error {
	info, err := r.docker.ContainerInspect(ctx, name)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect runner container %s: %w", name, err)
	}
	if info.State == nil {
		return fmt.Errorf("inspect runner container %s: missing state", name)
	}
	if info.State.Running || info.State.Paused || info.State.Restarting || info.State.Status == "running" || info.State.Status == "paused" || info.State.Status == "restarting" {
		return liveContainerError(name, runID, info, out)
	}
	// Removal by ID without force lets Docker reject a start racing this inspect.
	if err := r.docker.ContainerRemove(ctx, info.ID, container.RemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove exited runner container %s: %w", name, err)
	}
	return nil
}
func liveContainerError(name, runID string, info container.InspectResponse, out io.Writer) error {
	owner := ""
	if info.Config != nil {
		owner = info.Config.Labels[RunIDLabel]
	}
	if owner == runID {
		logline(out, "container %s is still running; leaving the earlier attempt alone", name)
		return fmt.Errorf("container %s: %w", name, ErrContainerRunning)
	}
	slog.Warn("runner: container name belongs to another owner", "container", name, "owner_run_id", owner, "run_id", runID)
	return fmt.Errorf("runner container %s is already in use", name)
}
