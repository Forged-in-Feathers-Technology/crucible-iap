// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/runner"
	"github.com/ponack/crucible-iap/internal/runs"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/testutil/dockerfake"
	"github.com/ponack/crucible-iap/internal/vault"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

type memoryLog struct {
	mu   sync.Mutex
	logs map[string][]byte
}

func (m *memoryLog) PutLog(_ context.Context, id string, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs[id] = append([]byte(nil), b...)
	return nil
}

type runHarness struct {
	pool       *pgxpool.Pool
	w          *RunWorker
	docker     *dockerfake.Engine
	stack, org string
	args       queue.RunJobArgs
}

func newRunHarness(t *testing.T, exit int64) *runHarness {
	t.Helper()
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	cfg := &config.Config{SecretKey: "test-secret", RunnerDefaultImage: "test@sha256:fixture", RunnerNetwork: "test", RunnerJobTimeoutMinutes: 1, RunnerMemoryLimit: "1g", RunnerCPULimit: "1", RunnerMaxConcurrent: 2}
	v := vault.New("test-secret")
	n := notify.New(pool, v, "http://localhost", "test-secret")
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	engine := policy.NewEngine()
	d := dockerfake.New(exit)
	w := &RunWorker{pool: pool, cfg: cfg, runner: runner.NewWithDocker(d, cfg), storage: &memoryLog{logs: make(map[string][]byte)}, vault: v, notifier: n, queue: q, engine: engine, finalizer: runs.NewFinalizer(pool, q, n, engine)}
	return &runHarness{pool: pool, w: w, docker: d, stack: stack, org: org, args: queue.RunJobArgs{StackID: stack, Tool: "opentofu", RunType: "proposed", RepoURL: "https://example.com/repo.git", RepoBranch: "main", ProjectRoot: ".", APIURL: "http://localhost"}}
}
func (h *runHarness) job(t *testing.T, status, kind string) *river.Job[queue.RunJobArgs] {
	t.Helper()
	a := h.args
	a.RunType = kind
	a.RunID = testutil.InsertRun(t, h.pool, h.stack, status, "tracked")
	return &river.Job[queue.RunJobArgs]{Args: a}
}

type fastRetry struct{}

func (fastRetry) NextRetry(*rivertype.JobRow) time.Time {
	return time.Now().Add(100 * time.Millisecond)
}
func (h *runHarness) client(t *testing.T) (*river.Client[pgx.Tx], string, <-chan *river.Event) {
	t.Helper()
	name := "p07_" + uuid.NewString()
	workers := river.NewWorkers()
	river.AddWorker(workers, h.w)
	c, err := river.NewClient(riverpgxv5.New(h.pool), &river.Config{Queues: map[string]river.QueueConfig{name: {MaxWorkers: 2}}, Workers: workers, FetchCooldown: 10 * time.Millisecond, FetchPollInterval: 20 * time.Millisecond, RetryPolicy: fastRetry{}})
	if err != nil {
		t.Fatal(err)
	}
	events, cancel := c.Subscribe(river.EventKindJobCancelled, river.EventKindJobCompleted, river.EventKindJobFailed)
	t.Cleanup(cancel)
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Stop(ctx)
		_, _ = h.pool.Exec(ctx, "DELETE FROM river_job WHERE queue=$1", name)
	})
	return c, name, events
}
func waitEvent(t *testing.T, events <-chan *river.Event, id int64) *river.Event {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e != nil && e.Job.ID == id {
				return e
			}
		case <-timeout:
			t.Fatal("timed out waiting for River event")
			return nil
		}
	}
}
func TestRunWorker_FailedRunStartsOneContainer(t *testing.T) {
	h := newRunHarness(t, 1)
	job := h.job(t, "queued", "tracked")
	c, name, events := h.client(t)
	insert, err := c.Insert(context.Background(), job.Args, &river.InsertOpts{Queue: name, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	e := waitEvent(t, events, insert.Job.ID)
	time.Sleep(5 * time.Second)
	var status, state string
	var attempt int
	if err := h.pool.QueryRow(context.Background(), "SELECT status FROM runs WHERE id=$1", job.Args.RunID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(context.Background(), "SELECT state,attempt FROM river_job WHERE id=$1", e.Job.ID).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	if h.docker.Starts() != 1 || status != "failed" || state != "cancelled" || attempt != 1 {
		t.Fatalf("containers=%d status=%s job=%s attempt=%d; want 1 failed cancelled 1", h.docker.Starts(), status, state, attempt)
	}
}
func TestRunWorker_RedeliveredJobStartsNothing(t *testing.T) {
	h := newRunHarness(t, 1)
	job := h.job(t, "queued", "tracked")
	_ = h.w.Work(context.Background(), job)
	before := runRow(t, h, job.Args.RunID)
	c, name, events := h.client(t)
	insert, err := c.Insert(context.Background(), job.Args, &river.InsertOpts{Queue: name, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	e := waitEvent(t, events, insert.Job.ID)
	after := runRow(t, h, job.Args.RunID)
	if e.Kind != river.EventKindJobCompleted || h.docker.Starts() != 1 || before != after {
		t.Fatalf("redelivery kind=%s starts=%d row unchanged=%v", e.Kind, h.docker.Starts(), before == after)
	}
}
func runRow(t *testing.T, h *runHarness, id string) string {
	t.Helper()
	var row string
	if err := h.pool.QueryRow(context.Background(), "SELECT row_to_json(r)::text FROM runs r WHERE id=$1", id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}
func TestRunWorker_ClaimStates(t *testing.T) {
	h := newRunHarness(t, 1)
	for _, kind := range []string{"tracked", "proposed", "destroy", "apply"} {
		for _, state := range []string{"queued", "confirmed", "preparing", "planning", "applying", "unconfirmed", "pending_approval", "finished", "failed", "canceled", "discarded"} {
			t.Run(kind+"/"+state, func(t *testing.T) { testClaimState(t, h, kind, state) })
		}
	}
}
func testClaimState(t *testing.T, h *runHarness, kind, state string) {
	job := h.job(t, state, kind)
	if state == "confirmed" {
		_, _ = h.pool.Exec(context.Background(), "UPDATE runs SET approved_at=now() WHERE id=$1", job.Args.RunID)
	}
	before := h.docker.Starts()
	row := runRow(t, h, job.Args.RunID)
	err := h.w.Work(context.Background(), job)
	claimable := kind == "apply" && state == "confirmed" || kind != "apply" && state == "queued"
	if claimable {
		if h.docker.Starts() != before+1 {
			t.Fatal("claimable job did not start")
		}
		return
	}
	after := runRow(t, h, job.Args.RunID)
	if err != nil || h.docker.Starts() != before || row != after {
		t.Fatalf("stale job changed run: err=%v starts delta=%d unchanged=%v", err, h.docker.Starts()-before, row == after)
	}
}
func TestRunWorker_ConcurrentDelivery(t *testing.T) {
	h := newRunHarness(t, 1)
	job := h.job(t, "queued", "tracked")
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { _ = h.w.Work(context.Background(), job) })
	}
	wg.Wait()
	if h.docker.Starts() != 1 {
		t.Fatalf("starts=%d want1", h.docker.Starts())
	}
}
func TestRunWorker_CanceledAfterClaim(t *testing.T) {
	h := newRunHarness(t, 1)
	job := h.job(t, "queued", "tracked")
	ctx := context.Background()
	_, err := h.pool.Exec(ctx, `CREATE FUNCTION p07_cancel_after_claim() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.status='preparing' THEN NEW.status='canceled'; END IF; RETURN NEW; END $$; CREATE TRIGGER p07_cancel_after_claim BEFORE UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION p07_cancel_after_claim()`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(ctx, `DROP TRIGGER p07_cancel_after_claim ON runs; DROP FUNCTION p07_cancel_after_claim()`)
	})
	err = h.w.Work(ctx, job)
	if err != nil || h.docker.Starts() != 0 {
		t.Fatalf("cancel after claim err=%v starts=%d", err, h.docker.Starts())
	}
}
func TestRunWorker_LockedStackFailsOnce(t *testing.T) {
	h := newRunHarness(t, 1)
	job := h.job(t, "queued", "tracked")
	_, _ = h.pool.Exec(context.Background(), "UPDATE stacks SET is_locked=true,lock_reason='maintenance' WHERE id=$1", h.stack)
	c, name, events := h.client(t)
	insert, err := c.Insert(context.Background(), job.Args, &river.InsertOpts{Queue: name, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	e := waitEvent(t, events, insert.Job.ID)
	if e.Kind != river.EventKindJobCancelled || h.docker.Starts() != 0 {
		t.Fatalf("kind=%s starts=%d", e.Kind, h.docker.Starts())
	}
}

func TestRunWorker_StaleHasNoSideEffects(t *testing.T) {
	h := newRunHarness(t, 1)
	for _, state := range []string{"failed", "confirmed"} {
		job := h.job(t, state, "apply") // confirmed without approved_at is also stale
		conn, err := h.pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(context.Background(), "LISTEN "+RunLogChannel(job.Args.RunID))
		if err != nil {
			t.Fatal(err)
		}
		before := runRow(t, h, job.Args.RunID)
		if err := h.w.Work(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		notification, _ := conn.Conn().WaitForNotification(ctx)
		cancel()
		conn.Release()
		var audits int
		_ = h.pool.QueryRow(context.Background(), "SELECT count(*) FROM audit_events WHERE resource_id=$1", job.Args.RunID).Scan(&audits)
		if notification != nil || audits != 0 || h.docker.Starts() != 0 || before != runRow(t, h, job.Args.RunID) {
			t.Fatalf("stale side effect: notification=%v audits=%d starts=%d", notification, audits, h.docker.Starts())
		}
	}
}

func TestRunWorker_TimeoutExceedsLongestRun(t *testing.T) {
	for _, minutes := range []int{0, 600} {
		w := &RunWorker{cfg: &config.Config{RunnerJobTimeoutMinutes: minutes}}
		maxMins := max(480, minutes)
		if got := w.Timeout(nil); got < time.Duration(maxMins+60)*time.Minute {
			t.Errorf("configured=%d timeout=%s want >=%dm", minutes, got, maxMins+60)
		}
	}
	if got := (&RunWorker{}).Timeout(nil); got < 540*time.Minute {
		t.Errorf("nil config timeout=%s want >=540m", got)
	}
}
