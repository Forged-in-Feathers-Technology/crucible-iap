// SPDX-License-Identifier: AGPL-3.0-or-later
package secretstore

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

// Another organisation's integration linked to a stack must never be decrypted.
func TestLoad_IgnoresForeignIntegrations(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	v := vault.New("synthetic-secret-key-32-characters!")
	stack := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO org_integrations (org_id, name, type, config_enc) VALUES ($1, gen_random_uuid()::text, 'github', 'x') RETURNING id`, testutil.InsertOrg(t, pool)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE stacks SET vcs_integration_id = $1, secret_integration_id = $1 WHERE id = $2`, id, stack); err != nil {
		t.Fatal(err)
	}

	if token, err := LoadVCSToken(ctx, pool, v, stack); err != nil || token != "" {
		t.Errorf("VCS token loaded from a foreign integration: err=%v", err)
	}
	if env, err := LoadForStack(ctx, pool, v, stack); err != nil || len(env) != 0 {
		t.Errorf("secrets loaded from a foreign integration: %d, err=%v", len(env), err)
	}
}
