// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/testutil/policyfake"
)

const freshAllow = `package crucible
plan := {"deny": [], "warn": []}`
const freshDeny = `package crucible
plan := {"deny": ["new policy denies"], "warn": []}`

func TestFinalizer_NewPolicyAfterEngineStartDenies(t *testing.T) {
	testFinalizerPolicyRefresh(t, "new", false)
}
func TestFinalizer_EditedPolicyAfterEngineStartDenies(t *testing.T) {
	testFinalizerPolicyRefresh(t, "edited", false)
}
func TestFinalizer_PolicyLoadFailureFailsClosed(t *testing.T) {
	t.Run("compile", func(t *testing.T) { testFinalizerPolicyRefresh(t, "compile", true) })
}

func TestFinalizer_InactivePolicyIsSkipped(t *testing.T) {
	ctx := context.Background()
	f, pool, org, stack := terminalFinalizer(t)
	run := testutil.InsertRun(t, pool, stack, "planning", "tracked")
	id := seedRefreshPolicy(t, f, pool, org, stack, "inactive")
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM river_job WHERE args->>'run_id'=$1`, run) })

	args := queue.RunJobArgs{RunID: run, StackID: stack, RunType: "tracked", Tool: "opentofu", AutoApply: true}
	if err := f.Complete(ctx, slog.Default(), org, args); err != nil {
		t.Fatalf("inactive policy blocked the run: %v", err)
	}
	var jobs, results int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE args->>'run_id'=$1`, run).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_policy_results WHERE run_id=$1 AND policy_id=$2`, run, id).Scan(&results); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 || results != 0 {
		t.Fatalf("jobs=%d results=%d, want apply queued and no result", jobs, results)
	}
}
func testFinalizerPolicyRefresh(t *testing.T, mode string, wantError bool) {
	t.Helper()
	ctx := context.Background()
	f, pool, org, stack := terminalFinalizer(t)
	run := testutil.InsertRun(t, pool, stack, "planning", "tracked")
	id := seedRefreshPolicy(t, f, pool, org, stack, mode)

	args := queue.RunJobArgs{RunID: run, StackID: stack, RunType: "tracked", Tool: "opentofu", AutoApply: true}
	err := f.Complete(ctx, slog.Default(), org, args)
	if err == nil {
		t.Errorf("mode=%s completion unexpectedly allowed", mode)
	}
	if wantError && (err == nil || !strings.Contains(err.Error(), id)) {
		t.Errorf("mode=%s error=%v lacks policy ID %s", mode, err, id)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id=$1`, run).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var jobs, results, audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE args->>'run_id'=$1`, run).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM river_job WHERE args->>'run_id'=$1`, run) })
	if status != "failed" || jobs != 0 {
		t.Errorf("status=%s jobs=%d want failed/0", status, jobs)
	}
	if wantError {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='policy.error' AND context::text LIKE '%'||$2||'%'`, run, id).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 1 {
			t.Errorf("policy.error audits=%d want1", audits)
		}
	} else {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_policy_results WHERE run_id=$1 AND policy_id=$2 AND allow=false`, run, id).Scan(&results); err != nil {
			t.Fatal(err)
		}
		if results != 1 {
			t.Errorf("denying policy results=%d want1", results)
		}
	}
}

func seedRefreshPolicy(t *testing.T, f *Finalizer, pool *pgxpool.Pool, org, stack, mode string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	body := freshDeny
	if mode == "edited" {
		body = freshAllow
	}
	if err := pool.QueryRow(ctx, `INSERT INTO policies(org_id,name,type,body) VALUES($1,'fresh-policy','post_plan',$2) RETURNING id`, org, body).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stack_policies(stack_id,policy_id) VALUES($1,$2)`, stack, id); err != nil {
		t.Fatal(err)
	}
	if mode == "edited" {
		if err := f.engine.Load(ctx, id, "fresh-policy", policy.TypePostPlan, freshAllow); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE policies SET body=$1,updated_at=now()+interval '1 second' WHERE id=$2`, freshDeny, id); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "inactive" {
		if _, err := pool.Exec(ctx, `UPDATE policies SET is_active=false WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "compile" {
		if _, err := pool.Exec(ctx, `UPDATE policies SET body='not valid rego' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestFinalizer_PolicyEnumerationFailureFailsClosed(t *testing.T) {
	for _, mode := range []string{"scan", "rows", "query", "load"} {
		t.Run(mode, func(t *testing.T) {
			f, pool, org, stack := terminalFinalizer(t)
			ctx := context.Background()
			var id string
			if err := pool.QueryRow(ctx, `INSERT INTO policies(org_id,name,type,body) VALUES($1,'allow','post_plan',$2) RETURNING id`, org, freshAllow).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO stack_policies(stack_id,policy_id) VALUES($1,$2)`, stack, id); err != nil {
				t.Fatal(err)
			}
			run := testutil.InsertRun(t, pool, stack, "planning", "tracked")
			fault := policyfake.Queryer{DB: pool, Match: "SELECT DISTINCT p.id", ScanFailure: mode == "scan", RowsFailure: mode == "rows", QueryFailure: mode == "query"}
			if mode == "load" {
				fault.Match = "SELECT id, name"
				fault.QueryFailure = true
			}
			f.policyDB = fault
			err := f.Complete(ctx, slog.Default(), org, queue.RunJobArgs{RunID: run, StackID: stack, RunType: "tracked", AutoApply: true})
			if err == nil || !strings.Contains(err.Error(), "policy") {
				t.Fatalf("error=%v", err)
			}
			var status string
			var jobs, audits int
			if err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id=$1`, run).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE args->>'run_id'=$1`, run).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='policy.error'`, run).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if status != "failed" || jobs != 0 || audits != 1 {
				t.Fatalf("status=%s jobs=%d audits=%d", status, jobs, audits)
			}
		})
	}
}
