// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/audit"
	cruciblemw "github.com/ponack/crucible-iap/internal/middleware"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const interrupted = `{"manifest":{"time":"t"},"future_field":{"big":12345678901234567890,"html":"<&>"},` +
	`"resources":[{"urn":"urn:pulumi:stack::project::t::kept","outputs":{"password":"do-not-show"}}],` +
	`"pending_operations":[{"type":"creating","resource":{"urn":"urn:pulumi:stack::project::t::orphan",` +
	`"inputs":{"password":"do-not-show"}}}]}`

type control struct {
	fixture
	org  string
	h    *ControlHandler
	user string // org admin
}

func newControl(t *testing.T) control {
	t.Helper()
	k := control{fixture: newFixture(t, true)}
	if err := k.pool.QueryRow(context.Background(), `SELECT org_id FROM stacks WHERE id = $1`,
		k.job.StackID).Scan(&k.org); err != nil {
		t.Fatal(err)
	}
	k.h = NewControlHandler(k.pool, NewLegacyAdopter(k.pool, &legacyTestReader{}))
	k.user = k.member(t, "admin")
	k.seed(t, interrupted, 1, false)
	return k
}

func (k control) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := k.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (k control) seed(t *testing.T, deployment string, pending int, invalid bool) {
	t.Helper()
	k.exec(t, `UPDATE pulumi_states SET deployment = $2, pending_ops = $3,
		invalid_checkpoint_at = CASE WHEN $4 THEN now() END WHERE stack_id = $1`,
		k.job.StackID, gzipped(t, []byte(deployment)), pending, invalid)
}

func (k control) member(t *testing.T, orgRole string) string {
	t.Helper()
	user := testutil.InsertUser(t, k.pool)
	k.exec(t, `INSERT INTO organization_members (org_id, user_id, role) VALUES ($1, $2, $3)`, k.org, user, orgRole)
	return user
}

// call sends a request as a principal, with the same route middleware the server uses.
func (k control) call(method, suffix, user, saRole, body string) *httptest.ResponseRecorder {
	e := echo.New()
	api := e.Group("/api/v1", func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set("userID", user)
			c.Set("orgID", k.org)
			if saRole != "" {
				c.Set("saRole", saRole)
			}
			return next(c)
		}
	})
	k.h.Register(api, cruciblemw.RequireRole(k.pool, cruciblemw.RoleMember))
	req := httptest.NewRequest(method, "/api/v1/stacks/"+k.job.StackID+"/pulumi-state"+suffix, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func (k control) status(t *testing.T, user, saRole string) (stateStatus, string) {
	t.Helper()
	res := k.call(http.MethodGet, "", user, saRole, "")
	var out stateStatus
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &out) != nil {
		t.Fatalf("status %d %s", res.Code, res.Body)
	}
	return out, res.Body.String()
}

func (k control) ack(user, body string) int {
	return k.call(http.MethodPost, "/acknowledge", user, "", body).Code
}

func (k control) clearPending(t *testing.T, user string) string {
	t.Helper()
	s, _ := k.status(t, k.user, "")
	return `{"revision":"` + s.Revision + `","clear_pending":true}`
}

func (k control) audits(t *testing.T) (n int) {
	t.Helper()
	if err := k.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_events WHERE action = 'pulumi.state.pending_acknowledged'
		  AND resource_id = $1 AND context::text NOT LIKE '%do-not-show%'
	`, k.job.StackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPulumiRecovery_StatusAndAcknowledge(t *testing.T) {
	k := newControl(t)
	s, body := k.status(t, k.user, "")
	if !s.Exists || s.PendingCount != 1 || len(s.PendingOperations) != 1 || s.PendingOperations[0].Type != "creating" ||
		!strings.HasSuffix(s.PendingOperations[0].URN, "::orphan") || !s.Capabilities.Acknowledge {
		t.Fatalf("status %s", body)
	}
	if strings.Contains(body, "do-not-show") || strings.Contains(body, "::kept") {
		t.Fatalf("status leaks state: %s", body)
	}
	if code := k.ack(k.user, k.clearPending(t, k.user)); code != http.StatusNoContent {
		t.Fatalf("acknowledge: %d", code)
	}
	after, _ := k.status(t, k.user, "")
	if after.PendingCount != 0 || after.Revision == s.Revision || k.audits(t) != 1 {
		t.Fatalf("after %+v", after)
	}
	k.assertOnlyPendingRemoved(t)
}

// Unknown fields and large numbers must survive the rewrite byte for byte.
func (k control) assertOnlyPendingRemoved(t *testing.T) {
	t.Helper()
	got, err := Store{pool: k.pool}.Export(context.Background(), k.job.StackID)
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []string{"12345678901234567890", `"<&>"`, "::kept", `"manifest"`} {
		if !strings.Contains(string(got), keep) {
			t.Errorf("lost %s: %s", keep, got)
		}
	}
	if strings.Contains(string(got), "pending_operations") {
		t.Fatalf("pending kept: %s", got)
	}
}

func TestPulumiRecovery_Roles(t *testing.T) {
	k := newControl(t)
	viewer, member := k.member(t, "viewer"), k.member(t, "member")
	check := func(name, user, saRole string, ack bool) {
		t.Helper()
		s, body := k.status(t, user, saRole)
		if s.Capabilities.Acknowledge != ack || (len(s.PendingOperations) > 0) != ack {
			t.Errorf("%s: %s", name, body)
		}
		if ack {
			return
		}
		if res := k.call(http.MethodPost, "/acknowledge", user, saRole, `{"revision":"0","clear_pending":true}`); res.Code != http.StatusForbidden {
			t.Errorf("%s acknowledge: %d", name, res.Code)
		}
	}
	check("open viewer", viewer, "", false)
	check("open member", member, "", true)
	check("sa viewer", "sa:x", "viewer", false)
	check("sa member", "sa:x", "member", true)

	// Restrict the stack: only listed members and org admins.
	approver, watcher := k.member(t, "member"), k.member(t, "member")
	k.exec(t, `INSERT INTO stack_members (stack_id, user_id, role) VALUES ($1, $2, 'approver'), ($1, $3, 'viewer')`,
		k.job.StackID, approver, watcher)
	check("listed approver", approver, "", true)
	check("listed viewer", watcher, "", false)
	check("org admin", k.user, "", true)
	if res := k.call(http.MethodGet, "", member, "", ""); res.Code != http.StatusForbidden {
		t.Errorf("unlisted member: %d", res.Code)
	}
	if k.audits(t) != 0 {
		t.Fatal("refused calls were audited")
	}
}

func TestPulumiRecovery_ServiceAccountAcknowledgeIsAudited(t *testing.T) {
	k := newControl(t)
	body := k.clearPending(t, k.user)
	if res := k.call(http.MethodPost, "/acknowledge", "sa:token-id", "member", body); res.Code != http.StatusNoContent {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
	if k.audits(t) != 1 {
		t.Fatal("not audited")
	}
}

func TestPulumiRecovery_StackBoundary(t *testing.T) {
	k, other := newControl(t), newControl(t)
	foreign := k
	foreign.org = other.org
	if res := foreign.call(http.MethodGet, "", other.user, "", ""); res.Code != http.StatusNotFound {
		t.Fatalf("cross-org: %d", res.Code)
	}
	if code := foreign.ack(other.user, `{"revision":"0","clear_pending":true}`); code != http.StatusNotFound {
		t.Fatalf("cross-org ack: %d", code)
	}
	k.exec(t, `UPDATE stacks SET tool = 'opentofu' WHERE id = $1`, k.job.StackID)
	if res := k.call(http.MethodGet, "", k.user, "", ""); res.Code != http.StatusNotFound {
		t.Fatalf("other tool: %d", res.Code)
	}
}

func TestPulumiRecovery_StaleRevisionAndWriter(t *testing.T) {
	k := newControl(t)
	if code := k.ack(k.user, `{"revision":"999","clear_pending":true}`); code != http.StatusConflict {
		t.Fatalf("stale: %d", code)
	}
	for _, body := range []string{`{}`, `{"revision":"0"}`, `{"revision":"x","clear_pending":true}`} {
		if code := k.ack(k.user, body); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", body, code)
		}
	}
	body := k.clearPending(t, k.user)
	k.exec(t, `INSERT INTO pulumi_updates (stack_id, run_id, kind, dry_run, epoch, token_expires_at, lease_expires_at)
		SELECT stack_id, $2, 'update', false, lease_epoch, now() + interval '1 hour', now() + interval '1 minute'
		FROM pulumi_states WHERE stack_id = $1`, k.job.StackID, k.job.RunID)
	if code := k.ack(k.user, body); code != http.StatusConflict {
		t.Fatalf("live writer: %d", code)
	}
	k.exec(t, `UPDATE pulumi_updates SET lease_expires_at = now() - interval '1 second' WHERE stack_id = $1`, k.job.StackID)
	if code := k.ack(k.user, body); code != http.StatusNoContent {
		t.Fatalf("expired writer: %d", code)
	}
}

func TestPulumiRecovery_InvalidCheckpointNeedsOwnConfirmation(t *testing.T) {
	k := newControl(t)
	k.seed(t, interrupted, 1, true)
	if code := k.ack(k.user, k.clearPending(t, k.user)); code != http.StatusNoContent {
		t.Fatalf("pending only: %d", code)
	}
	s, _ := k.status(t, k.user, "")
	if !s.InvalidCheckpoint {
		t.Fatal("flag cleared without confirmation")
	}
	body := `{"revision":"` + s.Revision + `","accept_last_checkpoint":true}`
	if code := k.ack(k.user, body); code != http.StatusNoContent {
		t.Fatalf("accept: %d", code)
	}
	if s, _ = k.status(t, k.user, ""); s.InvalidCheckpoint {
		t.Fatal("flag kept")
	}
	if code := k.ack(k.user, `{"revision":"`+s.Revision+`","accept_last_checkpoint":true}`); code != http.StatusConflict {
		t.Fatalf("nothing left: %d", code)
	}
}

func TestPulumiRecovery_PreviewBeforeAcknowledgeIsStale(t *testing.T) {
	k := newControl(t)
	k.seed(t, `{"resources":[]}`, 0, false)
	k.preview(t)
	k.seed(t, interrupted, 1, false)
	if code := k.ack(k.user, k.clearPending(t, k.user)); code != http.StatusNoContent {
		t.Fatalf("acknowledge: %d", code)
	}
	assertPulumiError(t, k.do(t, http.MethodPost, testPath+"/update", `{"options":{"dryRun":false}}`), http.StatusConflict)
}

func TestPulumiRecovery_ConcurrentReviews(t *testing.T) {
	k := newControl(t)
	body := k.clearPending(t, k.user)
	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- k.ack(k.user, body) }()
	}
	a, b := <-codes, <-codes
	if a+b != http.StatusNoContent+http.StatusConflict || k.audits(t) != 1 {
		t.Fatalf("codes %d %d", a, b)
	}
}

func TestPulumiRecovery_AuditFailureRollsBack(t *testing.T) {
	k := newControl(t)
	body := k.clearPending(t, k.user)
	k.h.appendAudit = func(context.Context, pgx.Tx, audit.Event) (int64, error) {
		return 0, errors.New("audit unavailable")
	}
	before, _ := k.status(t, k.user, "")
	if code := k.ack(k.user, body); code != http.StatusInternalServerError {
		t.Fatalf("%d", code)
	}
	after, _ := k.status(t, k.user, "")
	if after.PendingCount != 1 || after.Revision != before.Revision {
		t.Fatalf("state changed without audit: %+v", after)
	}
}
