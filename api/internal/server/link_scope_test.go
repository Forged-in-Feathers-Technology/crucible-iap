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

// An ID in a request body must not link another organisation's object.
func TestBodyLinks_OrgScope(t *testing.T) {
	pool := testutil.Pool(t)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, q, nil, nil, nil)
	victim, other := scopeFixture(t, pool), scopeFixture(t, pool)
	insert := func(sql string, org string) (id string) {
		t.Helper()
		if err := pool.QueryRow(context.Background(), sql, org).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const (
		poolSQL    = `INSERT INTO worker_pools (org_id, name, token_hash) VALUES ($1, 'p', 'x') RETURNING id`
		projectSQL = `INSERT INTO projects (org_id, slug, name) VALUES ($1, gen_random_uuid()::text, 'p') RETURNING id`
		tmplSQL    = `INSERT INTO stack_templates (org_id, name) VALUES ($1, gen_random_uuid()::text) RETURNING id`
		integSQL   = `INSERT INTO org_integrations (org_id, name, type, config_enc) VALUES ($1, gen_random_uuid()::text, 'github', 'x') RETURNING id`
		sourceSQL  = `INSERT INTO policy_git_sources (org_id, name, repo_url, webhook_secret) VALUES ($1, gen_random_uuid()::text, 'https://example.com/r', 'x') RETURNING id`
	)

	own := "/stacks/" + other.stack
	source := "/policy-git-sources/" + insert(sourceSQL, other.org)
	newStack := `{"name":"n","repo_url":"https://example.com/r","project_id":"`
	newSource := `{"name":"n","repo_url":"https://example.com/r","vcs_integration_id":"`
	for _, r := range []struct{ method, path, prefix, sql string }{
		{http.MethodPatch, own, `{"worker_pool_id":"`, poolSQL},
		{http.MethodPatch, own, `{"project_id":"`, projectSQL},
		{http.MethodPatch, own, `{"pr_preview_template_id":"`, tmplSQL},
		{http.MethodPost, "/stacks", newStack, projectSQL},
		{http.MethodPatch, source, `{"vcs_integration_id":"`, integSQL},
		{http.MethodPost, "/policy-git-sources", newSource, integSQL},
	} {
		foreign := r.prefix + insert(r.sql, victim.org) + `"}`
		if code := scopeRequest(s, r.method, r.path, other.token, foreign); code != http.StatusBadRequest {
			t.Errorf("%s %s %s with a foreign ID: %d, want 400", r.method, r.path, r.prefix, code)
		}
		mine := r.prefix + insert(r.sql, other.org) + `"}`
		if code := scopeRequest(s, r.method, r.path, other.token, mine); code >= http.StatusBadRequest {
			t.Errorf("%s %s %s with an own ID: %d", r.method, r.path, r.prefix, code)
		}
	}
}
