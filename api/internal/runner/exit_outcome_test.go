// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// slowStopDocker ends the container, and so the log stream and wait, before
// ContainerStop returns, which is the order a real engine can produce.
type slowStopDocker struct{ DockerAPI }

func (d slowStopDocker) ContainerStop(ctx context.Context, id string, opts container.StopOptions) error {
	err := d.DockerAPI.ContainerStop(ctx, id, opts)
	time.Sleep(200 * time.Millisecond)
	return err
}

func TestExecute_CancelReportedWhenContainerExitsBeforeStopReturns(t *testing.T) {
	d, spec, cfg := containerFixture()
	d.KeepRunning = true
	var lookups atomic.Int32
	spec.RunStatus = func(context.Context) (string, error) {
		if lookups.Add(1) > 1 {
			return "canceled", nil
		}
		return "planning", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped, err := NewWithDocker(slowStopDocker{d}, cfg).ExecuteConfirmed(ctx, spec, &bytes.Buffer{})
	if !errors.Is(err, ErrRunCanceled) || !stopped {
		t.Fatalf("err=%v stopped=%v, want a canceled run", err, stopped)
	}
}

// abortedWaitDocker cancels the run while waiting, so the wait error and the
// run context are ready at the same time.
type abortedWaitDocker struct {
	DockerAPI
	abort context.CancelFunc
}

func (d abortedWaitDocker) ContainerLogs(context.Context, string, container.LogsOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}

func (d abortedWaitDocker) ContainerWait(context.Context, string, container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	d.abort()
	errs := make(chan error, 1)
	errs <- context.Canceled
	return make(chan container.WaitResponse), errs
}

func TestExecute_AbortIsNotReportedAsWaitError(t *testing.T) {
	for range 40 {
		d, spec, cfg := containerFixture()
		d.KeepRunning = true
		ctx, cancel := context.WithCancel(context.Background())
		_, err := NewWithDocker(abortedWaitDocker{d, cancel}, cfg).ExecuteConfirmed(ctx, spec, &bytes.Buffer{})
		cancel()
		if err == nil || !strings.Contains(err.Error(), "server shutting down") {
			t.Fatalf("err=%v", err)
		}
	}
}
