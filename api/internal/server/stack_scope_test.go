// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const scopeSecret = "synthetic-secret-key-32-characters!"

type scopeOrg struct{ org, stack, policy, tag, token string }

func scopeFixture(t *testing.T, pool *pgxpool.Pool) scopeOrg {
	t.Helper()
	ctx := context.Background()
	o := scopeOrg{org: testutil.InsertOrg(t, pool)}
	o.stack = testutil.InsertStack(t, pool, o.org)
	user := testutil.InsertUser(t, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO organization_members (org_id, user_id, role) VALUES ($1,$2,'member')`, o.org, user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO policies (org_id, name, type, body) VALUES ($1,'gate','post_plan','package crucible') RETURNING id`, o.org).Scan(&o.policy); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO tags (org_id, name) VALUES ($1,'t') RETURNING id`, o.org).Scan(&o.tag); err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &auth.Claims{UserID: user, OrgID: o.org}).SignedString([]byte(scopeSecret))
	if err != nil {
		t.Fatal(err)
	}
	o.token = token
	return o
}

func attached(t *testing.T, pool *pgxpool.Pool, stack, policy string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM stack_policies WHERE stack_id=$1 AND policy_id=$2)`, stack, policy).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func scopeRequest(s *Server, method, path, token, body string) int {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.echo.ServeHTTP(rec, req)
	return rec.Code
}

// A member of one organisation must not reach another organisation's stack.
func TestStackRoutes_OrgScope(t *testing.T) {
	pool := testutil.Pool(t)
	q, err := queue.New(pool) // audit events with an org are queued for SIEM delivery
	if err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, q, nil, nil, nil)
	victim, other := scopeFixture(t, pool), scopeFixture(t, pool)
	gate := "/stacks/" + victim.stack + "/policies/" + victim.policy
	if code := scopeRequest(s, http.MethodPut, gate, victim.token, ""); code != http.StatusNoContent {
		t.Fatalf("owner attach: %d", code)
	}

	from := testutil.InsertRun(t, pool, victim.stack, "finished", "tracked")
	to := testutil.InsertRun(t, pool, victim.stack, "finished", "tracked")

	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/stacks/" + victim.stack},
		{http.MethodGet, "/stacks/" + victim.stack + "/policies"},
		{http.MethodPut, gate},
		{http.MethodDelete, gate},
		{http.MethodPost, "/stacks/" + victim.stack + "/notifications/test"},
		{http.MethodGet, "/stacks/" + victim.stack + "/plan-diff?from=" + from + "&to=" + to},
		{http.MethodPost, "/stacks/" + victim.stack + "/policy-packs"},
		{http.MethodGet, "/stacks/not-a-uuid/policies"},
	} {
		if code := scopeRequest(s, r.method, r.path, other.token, `{}`); code != http.StatusNotFound {
			t.Errorf("%s %s from another org: %d, want 404", r.method, r.path, code)
		}
	}
	if !attached(t, pool, victim.stack, victim.policy) {
		t.Fatal("another org detached the policy")
	}

	// Another org's policy or tag cannot be linked to the caller's own stack.
	if code := scopeRequest(s, http.MethodPut, "/stacks/"+other.stack+"/policies/"+victim.policy, other.token, ""); code != http.StatusNotFound {
		t.Errorf("foreign policy attach: %d, want 404", code)
	}
	if attached(t, pool, other.stack, victim.policy) {
		t.Error("foreign policy linked")
	}
	if code := scopeRequest(s, http.MethodPut, "/stacks/"+other.stack+"/tags", other.token, `{"tag_ids":["`+victim.tag+`"]}`); code != http.StatusBadRequest {
		t.Errorf("foreign tag: %d, want 400", code)
	}

	// The owner keeps full use of the routes.
	if code := scopeRequest(s, http.MethodGet, "/stacks/"+victim.stack+"/policies", victim.token, ""); code != http.StatusOK {
		t.Errorf("owner list: %d", code)
	}
	if code := scopeRequest(s, http.MethodPut, "/stacks/"+victim.stack+"/tags", victim.token, `{"tag_ids":["`+victim.tag+`"]}`); code != http.StatusNoContent {
		t.Errorf("owner tag: %d", code)
	}
	if code := scopeRequest(s, http.MethodDelete, gate, victim.token, ""); code != http.StatusNoContent || attached(t, pool, victim.stack, victim.policy) {
		t.Errorf("owner detach: %d", code)
	}
}

// Every registered stack route, whatever it calls its stack parameter, must be
// closed to other organisations.
func TestStackRoutes_AllClosedToOtherOrgs(t *testing.T) {
	pool := testutil.Pool(t)
	s := New(&config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}, pool, nil, nil, nil, nil, nil)
	victim, other := scopeFixture(t, pool), scopeFixture(t, pool)
	param := regexp.MustCompile(`:[A-Za-z_]+`)
	checked := 0
	for _, r := range s.echo.Routes() {
		if !strings.HasPrefix(r.Path, "/api/v1/stacks/:") || r.Method == echo.RouteNotFound {
			continue
		}
		path := strings.Replace(r.Path, param.FindString(r.Path), victim.stack, 1)
		path = strings.TrimPrefix(param.ReplaceAllString(path, victim.policy), "/api/v1")
		checked++
		if code := scopeRequest(s, r.Method, path, other.token, `{}`); code != http.StatusNotFound {
			t.Errorf("%s %s from another org: %d, want 404", r.Method, r.Path, code)
		}
	}
	if checked < 80 {
		t.Fatalf("only %d stack routes checked", checked)
	}
}
