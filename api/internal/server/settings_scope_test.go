// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// The settings row is shared by every organisation, so an organisation admin,
// which every user is in their own workspace, must not read it (it holds
// notification tokens and webhook URLs) or write it.
func TestSystemSettings_InstanceAdminOnly(t *testing.T) {
	pool := testutil.Pool(t)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	n := notify.New(pool, nil, "http://localhost", scopeSecret)
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, q, nil, n, nil)
	orgAdmin, operator := scopeFixture(t, pool), scopeFixture(t, pool)
	for _, o := range []scopeOrg{orgAdmin, operator} {
		if _, err := pool.Exec(context.Background(), `UPDATE organization_members SET role='admin' WHERE org_id=$1`, o.org); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(context.Background(), `UPDATE users SET is_instance_admin=true WHERE id IN (SELECT user_id FROM organization_members WHERE org_id=$1)`, operator.org); err != nil {
		t.Fatal(err)
	}

	routes := []struct{ method, path string }{{http.MethodGet, "/system/settings"}, {http.MethodPut, "/system/settings"}}
	for _, channel := range []string{"slack", "gotify", "ntfy", "discord", "teams"} {
		routes = append(routes, struct{ method, path string }{http.MethodPost, "/system/notifications/test-" + channel})
	}
	for _, r := range routes {
		if code := scopeRequest(s, r.method, r.path, orgAdmin.token, `{}`); code != http.StatusForbidden {
			t.Errorf("%s %s as org admin: %d, want 403", r.method, r.path, code)
		}
		if code := scopeRequest(s, r.method, r.path, operator.token, `{}`); code == http.StatusForbidden {
			t.Errorf("%s %s as instance admin: 403", r.method, r.path)
		}
	}
}

// Without CRUCIBLE_INSTANCE_ADMIN_EMAIL the local-auth account, which the
// operator configures, is the instance admin. Otherwise nobody would be.
func TestLocalLogin_InstanceAdminBootstrap(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		configured string
		want       bool
	}{"unset": {"", true}, "set to someone else": {"other@example.com", false}} {
		email := strings.ReplaceAll(name, " ", "-") + "-local@example.com"
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE slug IN (SELECT 'personal-' || left(id::text, 8) FROM users WHERE email=$1)`, email)
			_, _ = pool.Exec(ctx, `DELETE FROM users WHERE email=$1`, email)
		})
		s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost", LocalAuthEnabled: true,
			LocalAuthEmail: email, LocalAuthPassword: "synthetic-password", InstanceAdminEmail: tc.configured}, pool, nil, nil, nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/auth/local", strings.NewReader(`{"email":"`+email+`","password":"synthetic-password"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.echo.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: login %d %s", name, rec.Code, rec.Body)
		}
		var got bool
		if err := pool.QueryRow(ctx, `SELECT is_instance_admin FROM users WHERE email=$1`, email).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: instance admin=%v, want %v", name, got, tc.want)
		}
	}
}
