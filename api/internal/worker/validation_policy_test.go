// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/testutil/policyfake"
	"github.com/riverqueue/river"
)

const validationAllow = `package crucible
validation := {"deny":[],"warn":[]}`
const validationDeny = `package crucible
validation := {"deny":["new deny"],"warn":[]}`

func validationPolicyFixture(t *testing.T, body string) (*ValidationWorker, *pgxpool.Pool, string, string, string) {
	t.Helper()
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	w := &ValidationWorker{pool: pool, policyDB: pool, engine: policy.NewEngine(), reader: fakeStateReader{data: []byte(`{"resources":[]}`)}}
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO policies(org_id,name,type,body) VALUES($1,'validation','validation',$2) RETURNING id`, org, body).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO stack_policies(stack_id,policy_id) VALUES($1,$2)`, stack, id); err != nil {
		t.Fatal(err)
	}
	return w, pool, org, stack, id
}
func TestValidationWorker_NewPolicyAfterEngineStart(t *testing.T) {
	w, pool, _, stack, _ := validationPolicyFixture(t, validationDeny)
	err := w.Work(context.Background(), &river.Job[queue.ValidationArgs]{Args: queue.ValidationArgs{StackID: stack}})
	if err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT validation_status FROM stacks WHERE id=$1`, stack).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "fail" {
		t.Fatalf("status=%s want fail", status)
	}
}
func TestValidationWorker_PolicyLoadFailure(t *testing.T) {
	for _, mode := range []string{"compile"} {
		t.Run(mode, func(t *testing.T) {
			w, pool, _, stack, id := validationPolicyFixture(t, validationAllow)
			if err := w.engine.Load(context.Background(), id, "validation", policy.TypeValidation, validationAllow); err != nil {
				t.Fatal(err)
			}
			sql := `UPDATE policies SET body='invalid',updated_at=now()+interval '1 second' WHERE id=$1`
			if _, err := pool.Exec(context.Background(), sql, id); err != nil {
				t.Fatal(err)
			}
			err := w.Work(context.Background(), &river.Job[queue.ValidationArgs]{Args: queue.ValidationArgs{StackID: stack}})
			if err == nil || !strings.Contains(err.Error(), id) {
				t.Errorf("error=%v missingID=%s", err, id)
			}
			var audits int
			if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='policy.error' AND context::text LIKE '%'||$2||'%'`, stack, id).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if audits != 1 {
				t.Errorf("policy.error audits=%d want1", audits)
			}
			var status string
			if err := pool.QueryRow(context.Background(), `SELECT validation_status FROM stacks WHERE id=$1`, stack).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status == "pass" {
				t.Error("policy load failure marked validation pass")
			}
		})
	}
}

// With every attached policy switched off nothing was checked, so no pass.
func TestValidationWorker_InactivePolicyIsSkipped(t *testing.T) {
	w, pool, _, stack, id := validationPolicyFixture(t, validationDeny)
	if _, err := pool.Exec(context.Background(), `UPDATE policies SET is_active=false WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE stacks SET validation_status='fail' WHERE id=$1`, stack); err != nil {
		t.Fatal(err)
	}
	if err := w.Work(context.Background(), &river.Job[queue.ValidationArgs]{Args: queue.ValidationArgs{StackID: stack}}); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT validation_status FROM stacks WHERE id=$1`, stack).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "unknown" {
		t.Fatalf("status=%s want unknown", status)
	}
}

func TestValidationWorker_PolicyRowsError(t *testing.T) {
	for _, mode := range []string{"scan", "rows", "query", "load"} {
		t.Run(mode, func(t *testing.T) {
			w, pool, _, stack, id := validationPolicyFixture(t, validationAllow)
			if _, err := pool.Exec(context.Background(), `UPDATE stacks SET validation_status='pass' WHERE id=$1`, stack); err != nil {
				t.Fatal(err)
			}
			fault := policyfake.Queryer{DB: pool, Match: "SELECT p.id", ScanFailure: mode == "scan", RowsFailure: mode == "rows", QueryFailure: mode == "query"}
			if mode == "load" {
				fault.Match = "SELECT id, name"
				fault.QueryFailure = true
			}
			w.policyDB = fault
			err := w.Work(context.Background(), &river.Job[queue.ValidationArgs]{Args: queue.ValidationArgs{StackID: stack}})
			if err == nil {
				t.Fatal("partial/error policy list accepted")
			}
			if mode == "load" && !strings.Contains(err.Error(), id) {
				t.Fatalf("error=%v lacksID=%s", err, id)
			}
			var status string
			var audits int
			if err := pool.QueryRow(context.Background(), `SELECT validation_status FROM stacks WHERE id=$1`, stack).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='policy.error'`, stack).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if status != "unknown" || audits != 1 {
				t.Fatalf("status=%s audits=%d", status, audits)
			}
		})
	}
}
