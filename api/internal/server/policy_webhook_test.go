// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// Compliance pack sources are stored with an empty secret. The public webhook
// cannot authenticate a delivery for them, so it must refuse it.
func TestPolicyGitWebhook_EmptySecretRefused(t *testing.T) {
	pool := testutil.Pool(t)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, q, nil, nil, nil)
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO policy_git_sources (org_id, name, repo_url, webhook_secret)
		VALUES ($1, 'pack', 'https://example.com/r', '') RETURNING id`,
		testutil.InsertOrg(t, pool)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if code := scopeRequest(s, http.MethodPost, "/policy-git-webhooks/"+id, "", `{}`); code != http.StatusUnauthorized {
		t.Errorf("unsigned delivery: %d, want 401", code)
	}
}
