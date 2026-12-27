// SPDX-License-Identifier: AGPL-3.0-or-later
package policygit

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
)

// A source linked to another organisation's integration must sync without it.
func TestLoadSource_IgnoresForeignIntegration(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	var integ, source string
	if err := pool.QueryRow(ctx, `INSERT INTO org_integrations (org_id, name, type, config_enc) VALUES ($1, gen_random_uuid()::text, 'github', 'x') RETURNING id`, testutil.InsertOrg(t, pool)).Scan(&integ); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO policy_git_sources (org_id, name, repo_url, webhook_secret, vcs_integration_id) VALUES ($1, 's', 'https://example.com/r', 'x', $2) RETURNING id`, testutil.InsertOrg(t, pool), integ).Scan(&source); err != nil {
		t.Fatal(err)
	}

	got, err := (&PolicySyncWorker{pool: pool}).loadSource(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.integEnc) != 0 {
		t.Fatal("foreign integration config loaded")
	}
}
