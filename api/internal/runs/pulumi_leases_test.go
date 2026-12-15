// SPDX-License-Identifier: AGPL-3.0-or-later

package runs

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestFinalizer_ReleasesLeases(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	if _, err := pool.Exec(ctx, `UPDATE stacks SET tool='pulumi' WHERE id=$1`, stackID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		initial, want string
		complete      bool
	}{
		{"applying", "failed", false},
		{"applying", "finished", true},
		{"canceled", "canceled", false},
		{"canceled", "canceled", true},
	} {
		runID := testutil.InsertRun(t, pool, stackID, tc.initial, "tracked")
		if _, err := pool.Exec(ctx, `
			INSERT INTO pulumi_updates (stack_id, run_id, kind, dry_run, lease_expires_at, token_expires_at)
			VALUES ($1,$2,'update',false,now()+interval '5 minutes',now()+interval '5 minutes'),
			       ($1,$2,'preview',true,NULL,now()+interval '5 minutes')
		`, stackID, runID); err != nil {
			t.Fatal(err)
		}
		f := NewFinalizer(pool, nil, nil, nil)
		if tc.complete {
			// A successful internal execution outside the apply/proposed
			// branches avoids unrelated asynchronous side effects here.
			if err := f.Complete(ctx, slog.Default(), orgID, queue.RunJobArgs{
				RunID: runID, StackID: stackID, Tool: "pulumi", RunType: "apply-destroy",
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			cause := errors.New("test failure")
			if err := f.Fail(canceled, orgID, runID, cause); !errors.Is(err, cause) {
				t.Fatalf("expected original failure, got %v", err)
			}
		}
		var released int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pulumi_updates WHERE run_id=$1 AND completed_at IS NOT NULL AND status='released'
		`, runID).Scan(&released); err != nil || released != 2 {
			t.Fatalf("complete=%t released=%d err=%v", tc.complete, released, err)
		}
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id=$1`, runID).Scan(&status); err != nil || status != tc.want {
			t.Fatalf("complete=%t status=%s want=%s err=%v", tc.complete, status, tc.want, err)
		}
	}
}
