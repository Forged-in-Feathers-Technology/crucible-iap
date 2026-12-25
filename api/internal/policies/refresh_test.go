// SPDX-License-Identifier: AGPL-3.0-or-later
package policies

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/testutil/policyfake"
)

const refreshAllow = `package crucible
plan := {"deny":[],"warn":[]}`
const refreshDeny = `package crucible
plan := {"deny":["current deny"],"warn":[]}`

func refreshFixture(t *testing.T) (*pgxpool.Pool, *policy.Engine, string) {
	t.Helper()
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO policies(org_id,name,type,body) VALUES($1,'current','post_plan',$2) RETURNING id`, org, refreshAllow).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return pool, policy.NewEngine(), id
}
func TestPolicyRefresh_UnchangedVersion(t *testing.T) {
	pool, e, id := refreshFixture(t)
	for i := 0; i < 2; i++ {
		assertCurrent(t, pool, e, id, true)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE policies SET body=$1,updated_at=now()+interval '1 second' WHERE id=$2`, refreshDeny, id); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, pool, e, id, false)
}
func assertCurrent(t *testing.T, db Queryer, e *policy.Engine, id string, want bool) {
	t.Helper()
	result, records, err := EvaluateCurrentByIDs(context.Background(), db, e, []string{id, id}, map[string]any{})
	if err != nil || result.Allow != want || len(records) != 1 {
		t.Fatalf("allow=%v records=%d err=%v", result.Allow, len(records), err)
	}
}
func TestPolicyRefresh_CachedFailures(t *testing.T) {
	for _, mode := range []string{"delete", "compile", "query", "scan", "rows"} {
		t.Run(mode, func(t *testing.T) {
			pool, e, id := refreshFixture(t)
			assertCurrent(t, pool, e, id, true)
			var db Queryer = pool
			switch mode {
			case "delete":
				_, _ = pool.Exec(context.Background(), `DELETE FROM policies WHERE id=$1`, id)
			case "compile":
				_, _ = pool.Exec(context.Background(), `UPDATE policies SET body='invalid secret_marker',updated_at=now()+interval '1 second' WHERE id=$1`, id)
			default:
				db = policyfake.Queryer{DB: pool, Match: "SELECT id, name", QueryFailure: mode == "query", ScanFailure: mode == "scan", RowsFailure: mode == "rows"}
			}
			_, records, err := EvaluateCurrentByIDs(context.Background(), db, e, []string{id}, map[string]any{})
			if err == nil || !strings.Contains(err.Error(), id) || len(records) != 0 {
				t.Fatalf("records=%v error=%v", records, err)
			}
			if strings.Contains(err.Error(), "secret_marker") {
				t.Fatal("policy source exposed in error")
			}
		})
	}
}

// Deactivating a policy switches it off; it is not a load failure.
func TestPolicyRefresh_InactiveSkipped(t *testing.T) {
	pool, e, id := refreshFixture(t)
	assertCurrent(t, pool, e, id, true)
	if _, err := pool.Exec(context.Background(), `UPDATE policies SET is_active=false, body='not valid rego' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	result, records, err := EvaluateCurrentByIDs(context.Background(), pool, e, []string{id, id}, map[string]any{})
	if err != nil || !result.Allow || len(records) != 0 {
		t.Fatalf("allow=%v records=%v err=%v", result.Allow, records, err)
	}
}

func TestPolicyRefresh_EmptyIDs(t *testing.T) {
	result, records, err := EvaluateCurrentByIDs(context.Background(), nil, nil, nil, nil)
	if err != nil || !result.Allow || len(records) != 0 {
		t.Fatalf("result=%v records=%v err=%v", result, records, err)
	}
}
func TestPolicyRefresh_ConcurrentVersions(t *testing.T) {
	pool, e, id := refreshFixture(t)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 4; n++ {
				result, records, err := EvaluateCurrentByIDs(context.Background(), pool, e, []string{id}, map[string]any{})
				if err != nil || len(records) != 1 || result.Allow != records[0].Result.Allow {
					t.Errorf("result=%v records=%v err=%v", result, records, err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			body := refreshAllow
			if i%2 == 0 {
				body = refreshDeny
			}
			if _, err := pool.Exec(context.Background(), `UPDATE policies SET body=$1,updated_at=clock_timestamp() WHERE id=$2`, body, id); err != nil {
				t.Error(err)
			}
		}
	}()
	wg.Wait()
}
