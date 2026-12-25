// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
)

// ErrRunCanceled reports an operator cancellation, rather than a failed tool.
var ErrRunCanceled = errors.New("run canceled")

const (
	cancelPollInterval  = 3 * time.Second
	cancelStopGrace     = 30
	statusLookupTimeout = 5 * time.Second
	cleanupTimeout      = 15 * time.Second
)

type cancelWatch struct {
	done   chan struct{}
	cancel context.CancelFunc
	// requested is set before the stop starts: the engine can end the log
	// stream and the wait before ContainerStop returns.
	requested atomic.Bool
	stopped   bool // valid after done is closed
}

// canceled reports whether this watcher canceled the run and, if so, waits for
// the cleanup to finish to learn whether the container is gone.
func (w *cancelWatch) canceled() (stopped, ok bool) {
	if !w.requested.Load() {
		return false, false
	}
	<-w.done
	return w.stopped, true
}

func currentRunStatus(ctx context.Context, lookup func(context.Context) (string, error)) (string, error) {
	if lookup == nil {
		return "", nil
	}
	bounded, cancel := context.WithTimeout(ctx, statusLookupTimeout)
	defer cancel()
	return lookup(bounded)
}

// watchCancellation owns no log writer: the streaming goroutine writes the final
// cancellation line after joining it. Closing logs unblocks even failed cleanup.
func (r *Runner) watchCancellation(ctx context.Context, id, runID string, lookup func(context.Context) (string, error), logs io.Closer) *cancelWatch {
	watchCtx, cancel := context.WithCancel(ctx)
	w := &cancelWatch{done: make(chan struct{}), cancel: cancel}
	go func() {
		// Publish the result before closing logs wakes the streaming goroutine.
		defer logs.Close()
		defer close(w.done)
		ticker := time.NewTicker(cancelPollInterval)
		defer ticker.Stop()
		warned := false
		for {
			status, err := currentRunStatus(watchCtx, lookup)
			if err != nil && !warned && watchCtx.Err() == nil {
				slog.Warn("runner: run status lookup failed; continuing execution", "run_id", runID, "err", err)
				warned = true
			}
			if status == "canceled" && watchCtx.Err() == nil {
				w.requested.Store(true)
				w.stopped = r.stopCanceledContainer(id, runID)
				return
			}
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return w
}
func (w *cancelWatch) join() { w.cancel(); <-w.done }

func (r *Runner) stopCanceledContainer(id, runID string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cancelStopGrace)*time.Second+cleanupTimeout)
	err := r.docker.ContainerStop(ctx, id, container.StopOptions{Timeout: timeoutPtr(cancelStopGrace)})
	cancel()
	if err == nil || errdefs.IsNotFound(err) {
		return true
	}
	slog.Warn("runner: graceful stop failed; removing canceled container", "run_id", runID, "err", err)
	ctx, cancel = context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	err = r.docker.ContainerRemove(ctx, id, container.RemoveOptions{Force: true})
	if err != nil && !errdefs.IsNotFound(err) {
		slog.Warn("runner: canceled container cleanup failed", "run_id", runID, "err", err)
		return false
	}
	return true
}
