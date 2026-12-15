// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const oneResourceState = `{"resources":[{"mode":"managed","type":"aws_s3_bucket","name":"logs","instances":[{"attributes":{"id":"my-logs"}}]}]}`

// callAs runs one state read handler for stackID as userID in orgID. It sets the
// same context keys the JWT middleware sets ("orgID", "userID") and passes the
// params and query the handlers read. The version ID is a placeholder: access
// must be decided before any version lookup.
func callAs(t *testing.T, call func(c echo.Context) error, stackID, orgID, userID string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?address=aws_s3_bucket.logs&mode=managed", nil)
	c := e.NewContext(req, rec)
	c.SetParamNames("id", "versionID")
	c.SetParamValues(stackID, "00000000-0000-0000-0000-000000000001")
	c.Set("orgID", orgID)
	c.Set("userID", userID)
	return rec, call(c)
}

func addOrgMember(t *testing.T, pool *pgxpool.Pool, orgID, userID, role string) {
	t.Helper()
	// Rows are removed by ON DELETE CASCADE when testutil cleans up the org/user.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO organization_members (org_id, user_id, role) VALUES ($1, $2, $3)
	`, orgID, userID, role); err != nil {
		t.Fatalf("addOrgMember: %v", err)
	}
}

func addStackMember(t *testing.T, pool *pgxpool.Pool, stackID, userID, role string) {
	t.Helper()
	// Removed by ON DELETE CASCADE when testutil cleans up the stack/user.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO stack_members (stack_id, user_id, role) VALUES ($1, $2, $3)
	`, stackID, userID, role); err != nil {
		t.Fatalf("addStackMember: %v", err)
	}
}

// deniedByAccess reports whether err is the access refusal the state read
// handlers return: 403, or the 404 "stack not found" used to hide restricted
// stacks. Other 404s (for example "state version not found") are not refusals.
func deniedByAccess(err error) bool {
	var he *echo.HTTPError
	if !errors.As(err, &he) {
		return false
	}
	if he.Code == http.StatusForbidden {
		return true
	}
	msg, _ := he.Message.(string)
	return he.Code == http.StatusNotFound && msg == "stack not found"
}

// The state read endpoints must honour stack-level RBAC (see internal/access):
// once a stack has any stack_members row, only listed members and org admins may
// read it. An org member who is not listed must be refused, matching what the
// stack list and detail endpoints already do.
func TestStateReads_StackAccess(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	h := &Handler{pool: pool, reader: fakeReader{data: []byte(oneResourceState)}}

	endpoints := []struct {
		name string
		call func(c echo.Context) error
	}{
		{"ListResources", h.ListResources},
		{"GetResource", h.GetResource},
		{"ListOutputs", h.ListOutputs},
		{"ListVersions", h.ListVersions},
		{"GetVersionDiff", h.GetVersionDiff},
	}

	admin := testutil.InsertUser(t, pool)
	listed := testutil.InsertUser(t, pool)
	unlisted := testutil.InsertUser(t, pool)
	addOrgMember(t, pool, orgID, admin, "admin")
	addOrgMember(t, pool, orgID, listed, "member")
	addOrgMember(t, pool, orgID, unlisted, "member")

	wantAllowed := func(t *testing.T, userID string) {
		t.Helper()
		for _, ep := range endpoints {
			_, err := callAs(t, ep.call, stackID, orgID, userID)
			if deniedByAccess(err) {
				t.Errorf("%s: access refused, want allowed: %v", ep.name, err)
			}
		}
	}

	t.Run("unrestricted stack: any org member can read", func(t *testing.T) {
		wantAllowed(t, unlisted)
	})

	// Adding one stack member makes the stack restricted.
	addStackMember(t, pool, stackID, listed, "viewer")

	t.Run("restricted stack: listed member can read", func(t *testing.T) {
		wantAllowed(t, listed)
	})

	t.Run("restricted stack: org admin can read", func(t *testing.T) {
		wantAllowed(t, admin)
	})

	t.Run("restricted stack: unlisted org member is refused", func(t *testing.T) {
		for _, ep := range endpoints {
			rec, err := callAs(t, ep.call, stackID, orgID, unlisted)
			if !deniedByAccess(err) {
				t.Errorf("%s: want 403 or 404 stack-not-found for an unlisted member, got status %d, err %v", ep.name, rec.Code, err)
			}
		}
	})
}

// A listed member should get the data, not just "not refused": check the
// resource list and the single-resource view end to end.
func TestStateReads_ListedMemberGetsData(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	h := &Handler{pool: pool, reader: fakeReader{data: []byte(oneResourceState)}}

	listed := testutil.InsertUser(t, pool)
	addOrgMember(t, pool, orgID, listed, "member")
	addStackMember(t, pool, stackID, listed, "viewer")

	rec, err := callAs(t, h.ListResources, stackID, orgID, listed)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("ListResources: want 200, got %d, %v", rec.Code, err)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"display_name":"my-logs"`) {
		t.Fatalf("ListResources body lacks display_name: %s", body)
	}

	rec, err = callAs(t, h.GetResource, stackID, orgID, listed)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GetResource: want 200, got %d, %v", rec.Code, err)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"type":"aws_s3_bucket"`) {
		t.Fatalf("GetResource body lacks the resource: %s", body)
	}
}
