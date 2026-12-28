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

// The vault master key is shared by every organisation.
func TestBYOK_InstanceAdminOnly(t *testing.T) {
	pool := testutil.Pool(t)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, q, nil, nil, nil)
	orgAdmin, operator := scopeFixture(t, pool), scopeFixture(t, pool)
	for _, o := range []scopeOrg{orgAdmin, operator} {
		if _, err := pool.Exec(context.Background(), `UPDATE organization_members SET role='admin' WHERE org_id=$1`, o.org); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(context.Background(), `UPDATE users SET is_instance_admin=true WHERE id IN (SELECT user_id FROM organization_members WHERE org_id=$1)`, operator.org); err != nil {
		t.Fatal(err)
	}

	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/byok"},
		{http.MethodPost, "/byok/test"},
		{http.MethodPost, "/byok/enable"},
		{http.MethodPost, "/byok/rotate"},
		{http.MethodPost, "/byok/disable"},
	} {
		if code := scopeRequest(s, r.method, r.path, orgAdmin.token, `{}`); code != http.StatusForbidden {
			t.Errorf("%s %s as org admin: %d, want 403", r.method, r.path, code)
		}
		if code := scopeRequest(s, r.method, r.path, operator.token, `{}`); code == http.StatusForbidden {
			t.Errorf("%s %s as instance admin: 403", r.method, r.path)
		}
	}
}
