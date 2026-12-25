// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/ponack/crucible-iap/internal/runner"
	"github.com/riverqueue/river"
)

func waitStarts(t *testing.T, h *runHarness) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.docker.Starts() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("container never started")
}
func cancelRun(t *testing.T, h *runHarness, id string) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(), `UPDATE runs SET status='canceled' WHERE id=$1 AND status IN ('queued','preparing','planning','unconfirmed','pending_approval','applying')`, id); err != nil {
		t.Fatal(err)
	}
}
func TestRunWorker_CancelStopsContainer(t *testing.T) { testCancelContainer(t, false, false) }
func TestRunWorker_CancelStopFails(t *testing.T)      { testCancelContainer(t, true, false) }
func TestRunWorker_CancelThenDelete(t *testing.T)     { testCancelContainer(t, false, true) }
func testCancelContainer(t *testing.T, stopFails, deleted bool) {
	t.Helper()
	h := newRunHarness(t, 0)
	h.docker.KeepRunning = true
	if stopFails {
		h.docker.StopError = errors.New("docker stop unavailable")
	}
	job := h.job(t, "queued", "tracked")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	c, name, events := h.client(t)
	inserted, err := c.Insert(ctx, job.Args, &river.InsertOpts{Queue: name, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, h)
	cancelRun(t, h, job.Args.RunID)
	if deleted {
		if _, err := h.pool.Exec(ctx, "DELETE FROM runs WHERE id=$1", job.Args.RunID); err != nil {
			t.Fatal(err)
		}
	}
	e := waitEvent(t, events, inserted.Job.ID)
	if e.Kind != river.EventKindJobCancelled {
		t.Errorf("job kind=%s want cancelled", e.Kind)
	}
	if !deleted {
		var status string
		_ = h.pool.QueryRow(ctx, "SELECT status FROM runs WHERE id=$1", job.Args.RunID).Scan(&status)
		if status != "canceled" {
			t.Errorf("status=%s", status)
		}
	}
	var failures int
	_ = h.pool.QueryRow(ctx, "SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='run.failed'", job.Args.RunID).Scan(&failures)
	if failures != 0 {
		t.Errorf("failure audits=%d", failures)
	}
	checkCancelEvents(t, h)
	store := h.w.storage.(*memoryLog)
	store.mu.Lock()
	out := string(store.logs[job.Args.RunID])
	store.mu.Unlock()
	if !strings.Contains(out, "[crucible] run canceled") || strings.Contains(out, "run failed:") {
		t.Errorf("cancel log=%q", out)
	}
	if h.docker.Starts() != 1 {
		t.Errorf("starts=%d", h.docker.Starts())
	}
}

// cancelDuringImage simulates a cancellation arriving while the image is pulled.
type cancelDuringImage struct {
	runner.DockerAPI
	cancel func()
}

func (d cancelDuringImage) ImageInspect(ctx context.Context, id string, opts ...client.ImageInspectOption) (image.InspectResponse, error) {
	d.cancel()
	return d.DockerAPI.ImageInspect(ctx, id, opts...)
}
func checkCancelEvents(t *testing.T, h *runHarness) {
	t.Helper()
	stopped := false
	removed := false
	for _, e := range h.docker.Events() {
		if e.Operation == "stop" {
			stopped = true
			if e.Timeout == nil || *e.Timeout != 30 {
				t.Error("stop grace !=30")
			}
		}
		if e.Operation == "remove" && e.Force {
			if !stopped {
				t.Error("remove before stop")
			}
			removed = true
		}
	}
	if !stopped {
		t.Fatal("no stop recorded within 10 seconds")
	}
	if !removed {
		t.Fatal("owned container not force removed")
	}
}

func TestRunWorker_CancelBeforeStart(t *testing.T) {
	h := newRunHarness(t, 0)
	job := h.job(t, "queued", "tracked")
	d := cancelDuringImage{DockerAPI: h.docker, cancel: func() { cancelRun(t, h, job.Args.RunID) }}
	h.w.runner = runner.NewWithDocker(d, h.w.cfg)
	err := h.w.Work(context.Background(), job)
	if !errors.Is(err, runner.ErrRunCanceled) || h.docker.Starts() != 0 {
		t.Fatalf("err=%v starts=%d", err, h.docker.Starts())
	}
}
func TestRunWorker_CancelReleasesPulumiLeases(t *testing.T) {
	h := newRunHarness(t, 0)
	h.docker.KeepRunning = true
	job := h.job(t, "queued", "tracked")
	_, err := h.pool.Exec(context.Background(), `INSERT INTO pulumi_updates(stack_id,run_id,kind,dry_run,token_expires_at,lease_expires_at) VALUES($1,$2,'update',false,now()+interval '1 hour',now()+interval '1 hour')`, h.stack, job.Args.RunID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.w.Work(ctx, job) }()
	waitStarts(t, h)
	cancelRun(t, h, job.Args.RunID)
	select {
	case err := <-done:
		if !errors.Is(err, runner.ErrRunCanceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cancel did not finish")
	}
	var released bool
	if err := h.pool.QueryRow(context.Background(), "SELECT completed_at IS NOT NULL FROM pulumi_updates WHERE run_id=$1", job.Args.RunID).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("canceled run kept lease")
	}
}
func TestRunWorker_StatusLookupErrorKeepsRunning(t *testing.T) {
	// Exercise the exact callback contract without altering shared database schema.
	h := newRunHarness(t, 0)
	spec := runner.JobSpec{RunID: "01234567-0000-0000-0000-000000000000", Tool: "opentofu", RunType: "tracked", RunStatus: func(context.Context) (string, error) { return "", errors.New("database unavailable") }}
	var out bytes.Buffer
	stopped, err := h.w.runner.ExecuteConfirmed(context.Background(), spec, &out)
	if err != nil || !stopped || h.docker.Starts() != 1 {
		t.Fatalf("err=%v stopped=%v starts=%d", err, stopped, h.docker.Starts())
	}
	for _, e := range h.docker.Events() {
		if e.Operation == "stop" {
			t.Fatal("lookup error stopped healthy run")
		}
	}
}
