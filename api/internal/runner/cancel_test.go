// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

type failedCleanupDocker struct{ DockerAPI }

func (d failedCleanupDocker) ContainerRemove(context.Context, string, container.RemoveOptions) error {
	return errors.New("remove unavailable")
}
func TestExecute_CancelCleanupFailureUnblocksLogs(t *testing.T) {
	d, spec, cfg := containerFixture()
	d.KeepRunning = true
	d.StopError = errors.New("stop unavailable")
	var lookups atomic.Int32
	spec.RunStatus = func(context.Context) (string, error) {
		if lookups.Add(1) > 1 {
			return "canceled", nil
		}
		return "planning", nil
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	stopped, err := NewWithDocker(failedCleanupDocker{d}, cfg).ExecuteConfirmed(ctx, spec, &out)
	if !errors.Is(err, ErrRunCanceled) || stopped || time.Since(start) >= 2*time.Second {
		t.Fatalf("err=%v stopped=%v elapsed=%s", err, stopped, time.Since(start))
	}
}
