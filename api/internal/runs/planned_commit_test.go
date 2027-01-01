// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"strings"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestPinnedCommitEnv_Apply(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	stack := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	run := testutil.InsertRun(t, pool, stack, "confirmed", "tracked")

	// These tools re-read the repository at apply time, so without a recorded commit they may not run.
	for _, tool := range []string{"terragrunt", "ansible", "pulumi"} {
		for _, phase := range []string{"apply", "apply-destroy"} {
			if _, err := PinnedCommitEnv(ctx, pool, run, tool, phase); err == nil {
				t.Errorf("%s %s without a planned commit was allowed", tool, phase)
			}
		}
	}
	// OpenTofu applies the saved plan, so a run planned before the upgrade still applies.
	if env, err := PinnedCommitEnv(ctx, pool, run, "opentofu", "apply"); err != nil || env != nil {
		t.Errorf("opentofu without a planned commit = %v, %v", env, err)
	}

	sha := strings.Repeat("c", 40)
	if _, err := pool.Exec(ctx, `UPDATE runs SET planned_commit = $2 WHERE id = $1`, run, sha); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"opentofu", "ansible"} {
		env, err := PinnedCommitEnv(ctx, pool, run, tool, "apply")
		if err != nil || len(env) != 1 || env[0] != CommitEnvKey+"="+sha {
			t.Errorf("%s apply = %v, %v", tool, env, err)
		}
	}
}
