// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

func TestRunStatusWriters_AreGuarded(t *testing.T) {
	count := 0
	files := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			sql, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if !isRunStatusUpdate(sql) {
				return true
			}
			count++
			if !guardedRunStatus(sql) {
				t.Errorf("unguarded run status writer at %s: %s", files.Position(lit.Pos()), strings.Join(strings.Fields(sql), " "))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < 12 {
		t.Fatalf("only %d run status statements scanned", count)
	}
	t.Logf("scanned %d run status statements", count)
}
func isRunStatusUpdate(sql string) bool {
	sql = strings.ToLower(sql)
	return regexp.MustCompile(`(?s)update\s+runs\b.*?set\b.*?\bstatus\s*=`).MatchString(sql)
}
func guardedRunStatus(sql string) bool {
	sql = strings.ToLower(sql)
	parts := regexp.MustCompile(`\bwhere\b`).Split(sql, 2)
	if len(parts) != 2 {
		return false
	}
	where := strings.Split(parts[1], "returning")[0]
	if regexp.MustCompile(`\bstatus\s*(=|in\s*\()`).MatchString(where) {
		return true
	}
	match := regexp.MustCompile(`\bstatus\s+not\s+in\s*\(([^)]*)\)`).FindStringSubmatch(where)
	if len(match) != 2 {
		return false
	}
	for _, state := range []string{"finished", "failed", "canceled", "discarded"} {
		if !strings.Contains(match[1], "'"+state+"'") {
			return false
		}
	}
	return true
}
func terminalFinalizer(t *testing.T) (*Finalizer, *pgxpool.Pool, string, string) {
	t.Helper()
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	n := notify.New(pool, vault.New("test"), "http://localhost", "test")
	return NewFinalizer(pool, q, n, policy.NewEngine()), pool, org, stack
}
func TestFinalizer_TerminalRunsNeverMove(t *testing.T) {
	f, pool, org, stack := terminalFinalizer(t)
	for _, state := range []string{"finished", "failed", "canceled", "discarded"} {
		for _, writer := range []string{"fail", "proposed", "apply", "tracked", "auto", "preparing", "planning", "applying"} {
			t.Run(state+"/"+writer, func(t *testing.T) { testTerminalWriter(t, f, pool, org, stack, state, writer) })
		}
	}
}
func testTerminalWriter(t *testing.T, f *Finalizer, pool *pgxpool.Pool, org, stack, state, writer string) {
	ctx := context.Background()
	id := testutil.InsertRun(t, pool, stack, state, "tracked")
	_, err := pool.Exec(ctx, "UPDATE runs SET finished_at='2026-01-01T00:00:00Z' WHERE id=$1", id)
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("runner failure")
	switch writer {
	case "fail":
		if err := f.Fail(ctx, org, id, cause); !errors.Is(err, cause) {
			t.Fatal(err)
		}
	case "preparing", "planning", "applying":
		_ = f.SetStatus(ctx, org, id, writer, nil)
	default:
		kind := writer
		if kind == "auto" {
			kind = "tracked"
		}
		_ = f.Complete(ctx, slog.Default(), org, queue.RunJobArgs{RunID: id, StackID: stack, RunType: kind, Tool: "opentofu", AutoApply: writer == "auto"})
	}
	var got string
	var finished time.Time
	err = pool.QueryRow(ctx, "SELECT status,finished_at FROM runs WHERE id=$1", id).Scan(&got, &finished)
	if err != nil || got != state || finished.UTC().Format(time.RFC3339) != "2026-01-01T00:00:00Z" {
		t.Errorf("writer=%s status=%s finished=%s err=%v", writer, got, finished, err)
	}
	var audits, jobs int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM audit_events WHERE resource_id=$1", id).Scan(&audits)
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM river_job WHERE args->>'run_id'=$1", id).Scan(&jobs)
	if audits != 0 || jobs != 0 {
		t.Errorf("terminal side effects: audits=%d jobs=%d", audits, jobs)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM river_job WHERE args->>'run_id'=$1", id) })
}
func approvalContext(t *testing.T, pool *pgxpool.Pool, org, id, user string) (*Handler, echo.Context) {
	t.Helper()
	q, err := queue.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(pool, &config.Config{}, q, nil, nil)
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/approve", nil), httptest.NewRecorder())
	c.SetParamNames("id")
	c.SetParamValues(id)
	c.Set("userID", user)
	c.Set("orgID", org)
	c.Set("saRole", "admin")
	return h, c
}
func TestApprove_AutoApply(t *testing.T) {
	_, pool, org, stack := terminalFinalizer(t)
	user := testutil.InsertUser(t, pool)
	_, _ = pool.Exec(context.Background(), "UPDATE stacks SET auto_apply=true WHERE id=$1", stack)
	for _, kind := range []string{"tracked", "destroy"} {
		id := testutil.InsertRun(t, pool, stack, "pending_approval", kind)
		h, c := approvalContext(t, pool, org, id, user)
		if err := h.Approve(c); err != nil {
			t.Fatal(err)
		}
		var status, by string
		var at *time.Time
		err := pool.QueryRow(context.Background(), "SELECT status,approved_by,approved_at FROM runs WHERE id=$1", id).Scan(&status, &by, &at)
		want := "confirmed"
		jobsWant := 1
		if kind == "destroy" {
			want = "unconfirmed"
			jobsWant = 0
		}
		var jobs int
		_ = pool.QueryRow(context.Background(), "SELECT count(*) FROM river_job WHERE args->>'run_id'=$1", id).Scan(&jobs)
		if err != nil || status != want || by != user || at == nil || jobs != jobsWant {
			t.Fatalf("kind=%s status=%s by=%s at=%v jobs=%d err=%v", kind, status, by, at, jobs, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM river_job WHERE args->>'run_id'=$1", id) })
	}
}
func TestApprove_CanceledMeanwhile(t *testing.T)          { testApprovalRace(t, false) }
func TestApproveWithChain_CanceledMeanwhile(t *testing.T) { testApprovalRace(t, true) }
func testApprovalRace(t *testing.T, chain bool) {
	_, pool, org, stack := terminalFinalizer(t)
	user := testutil.InsertUser(t, pool)
	id := testutil.InsertRun(t, pool, stack, "pending_approval", "tracked")
	h, c := approvalContext(t, pool, org, id, user)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE runs SET status='canceled' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		if chain {
			result <- h.approveWithChain(c, id, user, []ChainStep{{Name: "approve", ApproverUserIDs: []string{user}}})
		} else {
			result <- h.Approve(c)
		}
	}()
	waitForApprovalLock(t, pool, id)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		var httpErr *echo.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != 409 {
			t.Fatalf("approval err=%v want409", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("approval did not unblock")
	}
	var audits, jobs int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM audit_events WHERE resource_id=$1 AND action='run.approved'", id).Scan(&audits)
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM river_job WHERE args->>'run_id'=$1", id).Scan(&jobs)
	if audits != 0 || jobs != 0 {
		t.Fatalf("canceled approval audits=%d jobs=%d", audits, jobs)
	}
}
func waitForApprovalLock(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		err := pool.QueryRow(context.Background(), "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query ILIKE '%runs%' AND pid<>pg_backend_pid())").Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("approval never blocked on canceled row " + id)
}
