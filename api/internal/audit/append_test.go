// SPDX-License-Identifier: AGPL-3.0-or-later

package audit_test

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestAuditAppend_FollowsTransaction(t *testing.T) {
	ctx := context.Background()
	pool := testutil.Pool(t)
	event := audit.Event{Action: "test.append", ResourceID: testutil.InsertOrg(t, pool)}
	count := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = $1 AND resource_id = $2`,
			event.Action, event.ResourceID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, commit := range []bool{false, true} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if id, err := audit.Append(ctx, tx, event); err != nil || id == 0 {
			t.Fatalf("append: %d %v", id, err)
		}
		end, want := tx.Rollback, 0
		if commit {
			end, want = tx.Commit, 1
		}
		if err := end(ctx); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != want {
			t.Fatalf("commit=%v: %d rows", commit, got)
		}
	}
}

func TestAuditAppend_ReportsFailure(t *testing.T) {
	ctx := context.Background()
	tx, err := testutil.Pool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := audit.Append(ctx, tx, audit.Event{Action: "test.append", ActorID: "not-a-uuid"}); err == nil {
		t.Fatal("expected an error")
	}
}
