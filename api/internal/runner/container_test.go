// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil/dockerfake"
)

type inspectDocker struct {
	DockerAPI
	state      string
	inspectErr error
	id         string
}

func (d inspectDocker) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	if d.inspectErr != nil {
		return container.InspectResponse{}, d.inspectErr
	}
	info, err := d.DockerAPI.ContainerInspect(ctx, id)
	if err == nil {
		info.ID = d.id
		info.State.Status = d.state
		info.State.Paused = d.state == "paused"
		info.State.Restarting = d.state == "restarting"
	}
	return info, err
}
func containerFixture() (*dockerfake.Engine, JobSpec, *config.Config) {
	return dockerfake.New(0), JobSpec{RunID: "01234567-0000-0000-0000-000000000001", RunType: "tracked", Tool: "opentofu"}, &config.Config{RunnerDefaultImage: "test@sha256:fixture", RunnerJobTimeoutMinutes: 1}
}
func TestExecute_LabelsContainer(t *testing.T) {
	d, spec, cfg := containerFixture()
	var out bytes.Buffer
	if _, err := NewWithDocker(d, cfg).ExecuteConfirmed(context.Background(), spec, &out); err != nil {
		t.Fatal(err)
	}
	for _, e := range d.Events() {
		if e.Operation == "create" {
			if e.Name != "crucible-run-01234567-tracked" || e.Labels["io.crucible.run-id"] != spec.RunID || e.Labels["io.crucible.run-type"] != spec.RunType {
				t.Fatalf("create=%+v", e)
			}
			return
		}
	}
	t.Fatal("missing create")
}
func TestExecute_RunningContainerOfSameRun(t *testing.T) {
	for _, state := range []string{"running", "paused", "restarting"} {
		t.Run(state, func(t *testing.T) {
			d, spec, cfg := containerFixture()
			id := d.Seed("crucible-run-01234567-tracked", map[string]string{"io.crucible.run-id": spec.RunID}, true)
			var out bytes.Buffer
			stopped, err := NewWithDocker(inspectDocker{DockerAPI: d, state: state, id: id}, cfg).ExecuteConfirmed(context.Background(), spec, &out)
			if !errors.Is(err, ErrContainerRunning) || stopped || !strings.Contains(out.String(), "still running") {
				t.Fatalf("stopped=%v err=%v log=%s", stopped, err, &out)
			}
			if len(d.Events()) != 0 {
				t.Fatalf("live container touched: %+v", d.Events())
			}
		})
	}
}
func TestExecute_RunningContainerOfOtherRun(t *testing.T) {
	for _, owner := range []string{"foreign-run-id", ""} {
		t.Run(fmt.Sprintf("owner=%s", owner), func(t *testing.T) {
			d, spec, cfg := containerFixture()
			d.Seed("crucible-run-01234567-tracked", map[string]string{"io.crucible.run-id": owner}, true)
			var out bytes.Buffer
			_, err := NewWithDocker(d, cfg).ExecuteConfirmed(context.Background(), spec, &out)
			if err == nil || len(d.Events()) != 0 {
				t.Fatalf("err=%v events=%+v", err, d.Events())
			}
			if owner != "" && strings.Contains(out.String(), owner) {
				t.Fatal("foreign identity leaked")
			}
		})
	}
}
func TestExecute_ExitedLeftoverIsRemoved(t *testing.T) {
	for _, state := range []string{"exited", "dead", "created"} {
		t.Run(state, func(t *testing.T) {
			d, spec, cfg := containerFixture()
			id := d.Seed("crucible-run-01234567-tracked", nil, false)
			var out bytes.Buffer
			if _, err := NewWithDocker(inspectDocker{DockerAPI: d, state: state, id: id}, cfg).ExecuteConfirmed(context.Background(), spec, &out); err != nil {
				t.Fatal(err)
			}
			e := d.Events()[0]
			if e.Operation != "remove" || e.ID != id || e.Force {
				t.Fatalf("leftover cleanup=%+v", e)
			}
		})
	}
}
func TestExecute_InspectErrorFailsAttempt(t *testing.T) {
	d, spec, cfg := containerFixture()
	var out bytes.Buffer
	_, err := NewWithDocker(inspectDocker{DockerAPI: d, inspectErr: errors.New("permission denied")}, cfg).ExecuteConfirmed(context.Background(), spec, &out)
	if err == nil || len(d.Events()) != 0 {
		t.Fatalf("err=%v events=%+v", err, d.Events())
	}
}
