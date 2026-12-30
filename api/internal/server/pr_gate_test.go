// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const hookSecret = "synthetic-webhook-secret"

var (
	shaOne = strings.Repeat("a", 40)
	shaTwo = strings.Repeat("b", 40)
)

type prFix struct {
	scopeOrg
	s    *Server
	pool *pgxpool.Pool
}

func newPRFix(t *testing.T) prFix {
	t.Helper()
	pool := testutil.Pool(t)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost"}
	f := prFix{scopeOrg: scopeFixture(t, pool), pool: pool,
		s: New(cfg, pool, nil, q, nil, notify.New(pool, nil, cfg.BaseURL, ""), nil)}
	f.exec(t, `UPDATE stacks SET webhook_secret = $2 WHERE id = $1`, f.stack, hookSecret)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM stacks WHERE org_id = $1`, f.org)
	})
	return f
}

func (f prFix) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f prFix) str(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var v string
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// hook delivers a signed GitHub event to a stack.
func (f prFix) hook(t *testing.T, stack, event, body string) {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(hookSecret))
	mac.Write([]byte(body))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/"+stack, strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	f.s.echo.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		t.Fatalf("webhook %s: %d %s", event, rec.Code, rec.Body)
	}
}

func prBody(action, headRepo, sha string) string {
	return fmt.Sprintf(`{"action":%q,"pull_request":{"number":7,"title":"t",
		"head":{"ref":"feature","sha":%q,"repo":{"full_name":%q}},
		"base":{"repo":{"full_name":"acme/infra"}}}}`, action, sha, headRepo)
}

func (f prFix) runs(t *testing.T, stack string) string {
	t.Helper()
	return f.str(t, `SELECT COALESCE(string_agg(status::text, ',' ORDER BY queued_at), '') FROM runs WHERE stack_id = $1`, stack)
}

func (f prFix) latest(t *testing.T, stack string) string {
	t.Helper()
	return f.str(t, `SELECT id FROM runs WHERE stack_id = $1 ORDER BY queued_at DESC LIMIT 1`, stack)
}

func (f prFix) jobs(t *testing.T, run string) string {
	t.Helper()
	return f.str(t, `SELECT count(*)::text FROM river_job WHERE args->>'run_id' = $1`, run)
}

func TestPRRun_WaitsForApproval(t *testing.T) {
	f := newPRFix(t)
	f.hook(t, f.stack, "pull_request", prBody("opened", "acme/infra", shaOne))
	if got := f.runs(t, f.stack); got != "awaiting_approval" {
		t.Fatalf("runs = %q, want awaiting_approval", got)
	}
	run := f.latest(t, f.stack)
	if got := f.jobs(t, run); got != "0" {
		t.Fatalf("%s jobs queued before approval", got)
	}

	// A new push replaces the held run: approval never carries over to a new commit.
	f.hook(t, f.stack, "pull_request", prBody("synchronize", "acme/infra", shaTwo))
	if got := f.runs(t, f.stack); got != "discarded,awaiting_approval" {
		t.Fatalf("runs = %q", got)
	}
	run = f.latest(t, f.stack)

	f.exec(t, `UPDATE organization_members SET role = 'viewer' WHERE org_id = $1`, f.org)
	if code := scopeRequest(f.s, http.MethodPost, "/runs/"+run+"/approve", f.token, ""); code != http.StatusForbidden {
		t.Fatalf("viewer approve: %d, want 403", code)
	}
	f.exec(t, `UPDATE organization_members SET role = 'member' WHERE org_id = $1`, f.org)
	if code := scopeRequest(f.s, http.MethodPost, "/runs/"+run+"/approve", f.token, ""); code != http.StatusNoContent {
		t.Fatalf("member approve: %d, want 204", code)
	}
	if got := f.str(t, `SELECT status::text FROM runs WHERE id = $1`, run); got != "queued" {
		t.Fatalf("status = %q, want queued", got)
	}
	if got := f.jobs(t, run); got != "1" {
		t.Fatalf("jobs = %s, want 1", got)
	}
}

func TestPRRun_ModesAndForks(t *testing.T) {
	for name, tc := range map[string]struct{ mode, headRepo, want string }{
		"off":      {"off", "acme/infra", ""},
		"auto":     {"auto", "acme/infra", "queued"},
		"fork":     {"auto", "stranger/infra", ""},
		"approval": {"approval", "acme/infra", "awaiting_approval"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPRFix(t)
			f.exec(t, `UPDATE stacks SET pr_run_mode = $2 WHERE id = $1`, f.stack, tc.mode)
			f.hook(t, f.stack, "pull_request", prBody("opened", tc.headRepo, shaOne))
			if got := f.runs(t, f.stack); got != tc.want {
				t.Fatalf("runs = %q, want %q", got, tc.want)
			}
		})
	}
}

// preview enables PR previews on the fixture stack, opens a PR and returns the preview stack.
func (f prFix) preview(t *testing.T) string {
	t.Helper()
	template := f.str(t, `INSERT INTO stack_templates (org_id, name, tool, repo_url) VALUES ($1, 'p', 'opentofu', 'https://example.com/repo.git') RETURNING id`, f.org)
	f.exec(t, `UPDATE stacks SET pr_preview_enabled = true, pr_preview_template_id = $2 WHERE id = $1`, f.stack, template)
	f.hook(t, f.stack, "pull_request", prBody("opened", "acme/infra", shaOne))
	for range 100 { // the preview is spawned in the background
		var id string
		if f.pool.QueryRow(context.Background(), `
			SELECT s.id FROM stacks s JOIN runs r ON r.stack_id = s.id WHERE s.preview_source_stack_id = $1`, f.stack).Scan(&id) == nil {
			return id
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no preview stack")
	return ""
}

func TestPRPreview_GatedAndNotTriggeredByPush(t *testing.T) {
	f := newPRFix(t)
	preview := f.preview(t)
	if got := f.runs(t, preview); got != "awaiting_approval" {
		t.Fatalf("preview runs = %q, want awaiting_approval", got)
	}

	// The preview stack tracks the PR branch; a push to it must not start a run.
	f.exec(t, `UPDATE stacks SET webhook_secret = $2 WHERE id = $1`, preview, hookSecret)
	f.hook(t, preview, "push", fmt.Sprintf(`{"ref":"refs/heads/feature","head_commit":{"id":%q}}`, shaTwo))
	if got := f.runs(t, preview); got != "awaiting_approval" {
		t.Fatalf("after push, preview runs = %q", got)
	}

	// Write access to the preview is not enough without write access to its source stack.
	run := f.latest(t, preview)
	f.exec(t, `INSERT INTO stack_members (stack_id, user_id, role) VALUES ($1, $2, 'approver')`, f.stack, testutil.InsertUser(t, f.pool))
	if code := scopeRequest(f.s, http.MethodPost, "/runs/"+run+"/approve", f.token, ""); code != http.StatusForbidden {
		t.Fatalf("approve without source access: %d, want 403", code)
	}
}

func TestPRPreview_Close(t *testing.T) {
	t.Run("never approved", func(t *testing.T) {
		f := newPRFix(t)
		preview := f.preview(t)
		f.hook(t, f.stack, "pull_request", prBody("closed", "acme/infra", shaTwo))
		if got := f.str(t, `SELECT count(*)::text FROM stacks WHERE id = $1`, preview); got != "0" {
			t.Fatal("preview stack that never ran was not removed")
		}
		if got := f.runs(t, f.stack); got != "discarded" {
			t.Fatalf("source runs = %q, want discarded", got)
		}
	})
	t.Run("destroys the approved commit", func(t *testing.T) {
		f := newPRFix(t)
		preview := f.preview(t)
		run := f.latest(t, preview)
		if code := scopeRequest(f.s, http.MethodPost, "/runs/"+run+"/approve", f.token, ""); code != http.StatusNoContent {
			t.Fatalf("approve: %d", code)
		}
		f.exec(t, `UPDATE runs SET status = 'finished', started_at = now() WHERE id = $1`, run)
		f.hook(t, f.stack, "pull_request", prBody("closed", "acme/infra", shaTwo))
		got := f.str(t, `SELECT status::text || ' ' || commit_sha FROM runs WHERE stack_id = $1 AND type = 'destroy'`, preview)
		if got != "queued "+shaOne {
			t.Fatalf("destroy run = %q, want queued at the approved commit", got)
		}
	})
}

func TestPRRunMode_Setting(t *testing.T) {
	f := newPRFix(t)
	path := "/stacks/" + f.stack
	if code := scopeRequest(f.s, http.MethodPatch, path, f.token, `{"pr_run_mode":"always"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid mode: %d, want 400", code)
	}
	if code := scopeRequest(f.s, http.MethodPatch, path, f.token, `{"pr_run_mode":"auto"}`); code != http.StatusOK {
		t.Fatalf("set auto: %d", code)
	}
	if got := f.str(t, `SELECT pr_run_mode FROM stacks WHERE id = $1`, f.stack); got != "auto" {
		t.Fatalf("mode = %q", got)
	}
	f.exec(t, `INSERT INTO stack_members (stack_id, user_id, role) VALUES ($1, $2, 'approver')`, f.stack, testutil.InsertUser(t, f.pool))
	if code := scopeRequest(f.s, http.MethodPatch, path, f.token, `{"pr_run_mode":"off"}`); code != http.StatusForbidden {
		t.Fatalf("restricted stack: %d, want 403", code)
	}
}

// Redelivering a stored pull request event must not get around the setting.
func TestPRRun_RedeliveryIsGated(t *testing.T) {
	f := newPRFix(t)
	f.hook(t, f.stack, "pull_request", prBody("opened", "acme/infra", shaOne))
	delivery := f.str(t, `SELECT id FROM webhook_deliveries WHERE stack_id = $1 LIMIT 1`, f.stack)
	path := "/stacks/" + f.stack + "/webhook-deliveries/" + delivery + "/redeliver"

	if code := scopeRequest(f.s, http.MethodPost, path, f.token, ""); code != http.StatusCreated {
		t.Fatalf("redeliver: %d", code)
	}
	if got := f.runs(t, f.stack); got != "discarded,awaiting_approval" {
		t.Fatalf("runs = %q, want the redelivery held", got)
	}
	f.exec(t, `UPDATE stacks SET pr_run_mode = 'off' WHERE id = $1`, f.stack)
	if code := scopeRequest(f.s, http.MethodPost, path, f.token, ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("redeliver with PR runs off: %d, want 422", code)
	}
}
