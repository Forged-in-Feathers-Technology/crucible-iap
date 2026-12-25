// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

type compatArgs struct {
	N int `json:"n"`
}

func (compatArgs) Kind() string { return "compat_probe" }

type compatWorker struct {
	river.WorkerDefaults[compatArgs]
	worked *atomic.Int32
}

func (w *compatWorker) Work(context.Context, *river.Job[compatArgs]) error {
	w.worked.Add(1)
	return nil
}

// startRiver runs a River client on a freshly migrated, isolated database.
func startRiver(t *testing.T, ctx context.Context) (*pgxpool.Pool, *river.Client[pgx.Tx], <-chan *river.Event, *atomic.Int32) {
	t.Helper()
	raw, _ := isolatedDatabase(t)
	if err := Migrate(raw, false); err != nil {
		t.Fatal(err)
	}
	pool, err := Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	worked := &atomic.Int32{}
	workers := river.NewWorkers()
	river.AddWorker(workers, &compatWorker{worked: worked})
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:  map[string]river.QueueConfig{"compat": {MaxWorkers: 1}},
		Workers: workers,
	})
	if err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	t.Cleanup(unsubscribe)
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Stop(stopCtx); err != nil {
			t.Errorf("stop river: %v", err)
		}
	})
	return pool, client, events, worked
}

func awaitCompleted(t *testing.T, ctx context.Context, events <-chan *river.Event, id int64) {
	t.Helper()
	select {
	case event := <-events:
		if event.Job.ID != id || event.Job.State != "completed" {
			t.Fatalf("job %d state %s, want %d completed", event.Job.ID, event.Job.State, id)
		}
	case <-ctx.Done():
		t.Fatal("job did not complete")
	}
}

func jobCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = 'compat_probe'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var compatOpts = &river.InsertOpts{Queue: "compat"}

func TestDatabaseCompatibility_River(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	pool, client, events, worked := startRiver(t, ctx)
	res, err := client.Insert(ctx, compatArgs{N: 1}, compatOpts)
	if err != nil {
		t.Fatal(err)
	}
	awaitCompleted(t, ctx, events, res.Job.ID)
	if worked.Load() != 1 || jobCount(t, ctx, pool) != 1 {
		t.Fatalf("worked=%d jobs=%d", worked.Load(), jobCount(t, ctx, pool))
	}
}

func TestDatabaseCompatibility_InsertTxRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	pool, client, events, worked := startRiver(t, ctx)
	insert := func(n int) (pgx.Tx, int64) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.InsertTx(ctx, tx, compatArgs{N: n}, compatOpts)
		if err != nil {
			t.Fatal(err)
		}
		return tx, res.Job.ID
	}
	tx, _ := insert(1)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := jobCount(t, ctx, pool); got != 0 {
		t.Fatalf("rolled back insert left %d jobs", got)
	}
	tx, id := insert(2)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	awaitCompleted(t, ctx, events, id)
	if worked.Load() != 1 {
		t.Fatalf("worked=%d", worked.Load())
	}
}

func TestDatabaseCompatibility_MigrateAndMultiHost(t *testing.T) {
	raw, _ := isolatedDatabase(t)
	dsn := fallbackDSN(t, raw)
	if err := Migrate(dsn, false); err != nil {
		t.Fatalf("multi-host migration: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var version string
	if err := pool.QueryRow(ctx, "SHOW server_version_num").Scan(&version); err != nil {
		t.Fatal(err)
	}
	num, err := strconv.Atoi(version)
	if err != nil || pool.Config().MaxConns != 3 {
		t.Fatalf("version=%q max_conns=%d", version, pool.Config().MaxConns)
	}
	t.Logf("server_version_num=%d", num)
	// CI must test the major version that Compose bundles.
	if os.Getenv("CI") != "" && num/10000 != 17 {
		t.Fatalf("CI database is Postgres %d, want 17", num/10000)
	}
}
