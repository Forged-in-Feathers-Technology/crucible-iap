// SPDX-License-Identifier: AGPL-3.0-or-later
package envvars

import (
	"context"
	"slices"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

// A variable another organisation planted on a stack, such as before the route
// guard existed, must never reach a run's environment.
func TestLoadForStack_IgnoresForeignVars(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	v := vault.New("synthetic-secret-key-32-characters!")
	org, other := testutil.InsertOrg(t, pool), testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	for owner, name := range map[string]string{org: "OWN", other: "PLANTED"} {
		enc, err := v.Encrypt(stack, []byte("value"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO stack_env_vars (stack_id, org_id, name, value_enc) VALUES ($1,$2,$3,$4)`, stack, owner, name, enc); err != nil {
			t.Fatal(err)
		}
	}

	got, err := LoadForStack(ctx, pool, v, stack)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"OWN=value"}) {
		t.Fatalf("env=%v, want only the stack's own organisation", got)
	}
}
