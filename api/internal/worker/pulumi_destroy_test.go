// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/riverqueue/river"
)

func TestQueuedPulumiDestroyDoesNotReopenRun(t *testing.T) {
	ctx := context.Background()
	db := testutil.Pool(t)
	stackID := testutil.InsertStack(t, db, testutil.InsertOrg(t, db))
	// No runner is configured. A stale job must return before dispatching.
	worker := &RunWorker{pool: db}
	for _, originalStatus := range []string{"canceled", "preparing"} {
		t.Run(originalStatus, func(t *testing.T) {
			runID := testutil.InsertRun(t, db, stackID, originalStatus, "destroy")
			if _, err := db.Exec(ctx, "UPDATE runs SET approved_at = now() WHERE id = $1", runID); err != nil {
				t.Fatal(err)
			}
			job := &river.Job[queue.RunJobArgs]{Args: queue.RunJobArgs{
				RunID: runID, StackID: stackID, Tool: "pulumi", RunType: "apply",
			}}
			if err := worker.Work(ctx, job); err != nil {
				t.Fatal(err)
			}
			var status string
			if err := db.QueryRow(ctx, "SELECT status FROM runs WHERE id = $1", runID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != originalStatus {
				t.Fatalf("status = %q, want %q", status, originalStatus)
			}
		})
	}
}
