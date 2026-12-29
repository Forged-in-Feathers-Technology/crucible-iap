// SPDX-License-Identifier: AGPL-3.0-or-later
package orgs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// accept creates an invite from inviter, applies change, then accepts it and returns the status.
func accept(t *testing.T, pool *pgxpool.Pool, change string) int {
	t.Helper()
	ctx := context.Background()
	org := testutil.InsertOrg(t, pool)
	inviter, invitee := testutil.InsertUser(t, pool), testutil.InsertUser(t, pool)
	raw := uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organization_members (org_id, user_id, role) VALUES ($1, $2, 'admin')`, []any{org, inviter}},
		{`INSERT INTO org_invites (org_id, email, role, token_hash, invited_by) VALUES ($1, 'x@example.invalid', 'admin', $2, $3)`, []any{org, hashToken(raw), inviter}},
		{change, []any{org, inviter}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/", nil), rec)
	c.SetParamNames("token")
	c.SetParamValues(raw)
	c.Set("userID", invitee)
	err := NewHandler(pool).AcceptInvite(c)
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	if err != nil {
		t.Fatalf("AcceptInvite: %v", err)
	}
	return rec.Code
}

func TestAcceptInvite_RequiresInviterStillAdmin(t *testing.T) {
	pool := testutil.Pool(t)
	for name, tc := range map[string]struct {
		change string
		want   int
	}{
		"still admin": {`SELECT $1::uuid, $2::uuid`, http.StatusOK},
		"removed":     {`DELETE FROM organization_members WHERE org_id = $1 AND user_id = $2`, http.StatusNotFound},
		"demoted":     {`UPDATE organization_members SET role = 'member' WHERE org_id = $1 AND user_id = $2`, http.StatusNotFound},
	} {
		if got := accept(t, pool, tc.change); got != tc.want {
			t.Errorf("%s: status = %d, want %d", name, got, tc.want)
		}
	}
}
