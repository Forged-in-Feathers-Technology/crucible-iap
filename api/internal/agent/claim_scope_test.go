// SPDX-License-Identifier: AGPL-3.0-or-later
package agent

import (
	"context"
	"net/http"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
)

// A stack pointed at another organisation's pool, such as before the link was
// validated, must not have its runs handed to that pool's agent.
func TestClaimIgnoresForeignStacks(t *testing.T) {
	f := newPoolFixture(t)
	stack := testutil.InsertStack(t, f.db, testutil.InsertOrg(t, f.db))
	run := testutil.InsertRun(t, f.db, stack, "queued", "tracked")
	f.exec(`UPDATE runs SET worker_pool_id = $1 WHERE id = $2`, f.workerID, run)

	rec := f.call(f.h.Claim, f.workerID, "", "")
	var status string
	if err := f.db.QueryRow(context.Background(), "SELECT status FROM runs WHERE id = $1", run).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNoContent || status != "queued" {
		t.Fatalf("claim: HTTP %d, run status %q", rec.Code, status)
	}
}
