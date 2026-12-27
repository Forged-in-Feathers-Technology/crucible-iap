// SPDX-License-Identifier: AGPL-3.0-or-later
package varsets

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

func attachSet(t *testing.T, pool *pgxpool.Pool, v *vault.Vault, setOrg, stack, name string) {
	t.Helper()
	ctx := context.Background()
	var set string
	if err := pool.QueryRow(ctx, `INSERT INTO variable_sets (org_id, name) VALUES ($1, $2) RETURNING id`, setOrg, name).Scan(&set); err != nil {
		t.Fatal(err)
	}
	enc, err := v.EncryptFor("crucible-varset:"+set, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO variable_set_vars (variable_set_id, org_id, name, value_enc, is_secret) VALUES ($1,$2,$3,$4,false)`, set, setOrg, name, enc); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stack_variable_sets (stack_id, variable_set_id, org_id) VALUES ($1,$2,$3)`, stack, set, setOrg); err != nil {
		t.Fatal(err)
	}
}

// A link to another organisation's set, such as one planted before the route
// guard existed, must never reach a run's environment.
func TestLoadForStack_IgnoresForeignSets(t *testing.T) {
	pool := testutil.Pool(t)
	v := vault.New("synthetic-secret-key-32-characters!")
	org, other := testutil.InsertOrg(t, pool), testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	attachSet(t, pool, v, org, stack, "OWN")
	attachSet(t, pool, v, other, stack, "PLANTED")

	got, err := LoadForStack(context.Background(), pool, v, stack)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"OWN=value"}) {
		t.Fatalf("env=%v, want only the stack's own organisation", got)
	}
}
