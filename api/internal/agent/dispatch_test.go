// SPDX-License-Identifier: AGPL-3.0-or-later
package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

type poolFixture struct {
	t                    *testing.T
	db                   *pgxpool.Pool
	h                    *Handler
	org, stack, workerID string
}

func newPoolFixture(t *testing.T) poolFixture {
	t.Helper()
	db := testutil.Pool(t)
	f := poolFixture{t: t, db: db, org: testutil.InsertOrg(t, db)}
	f.stack = testutil.InsertStack(t, db, f.org)
	if err := db.QueryRow(context.Background(), `
		INSERT INTO worker_pools (org_id, name, token_hash) VALUES ($1, 'dispatch-test', 'unused') RETURNING id
	`, f.org).Scan(&f.workerID); err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE stacks SET tool = 'pulumi', worker_pool_id = $1 WHERE id = $2", f.workerID, f.stack)
	cfg := &config.Config{SecretKey: "fixture", RunnerJobTimeoutMinutes: 30}
	v, err := vault.LoadOrCreate(context.Background(), db, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	f.h = NewHandler(db, cfg, v, nil, nil, nil, nil)
	return f
}

func (f poolFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// queue creates a run whose per-run override selects an external backend.
func (f poolFixture) queue(status string) string {
	f.t.Helper()
	run := testutil.InsertRun(f.t, f.db, f.stack, status, "tracked")
	f.exec(`UPDATE runs SET worker_pool_id = $1, var_overrides = '{PULUMI_BACKEND_URL=s3://elsewhere}',
		planned_commit = repeat('a', 40) WHERE id = $2`,
		f.workerID, run)
	return run
}

func (f poolFixture) call(handler echo.HandlerFunc, poolID, runID, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set("poolID", poolID)
	c.Set("orgID", f.org)
	c.SetParamNames("runID")
	c.SetParamValues(runID)
	if err := handler(c); err != nil {
		c.Echo().HTTPErrorHandler(err, c)
	}
	return rec
}

func (f poolFixture) claim() JobSpec {
	f.t.Helper()
	rec := f.call(f.h.Claim, f.workerID, "", "")
	var spec JobSpec
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		f.t.Fatalf("claim: HTTP %d %v", rec.Code, err)
	}
	return spec
}

func (f poolFixture) released(run string) bool {
	f.t.Helper()
	var done bool
	if err := f.db.QueryRow(context.Background(),
		`SELECT pulumi_dispatch_finished_at IS NOT NULL FROM runs WHERE id = $1`, run).Scan(&done); err != nil {
		f.t.Fatal(err)
	}
	return done
}

func TestDeniedClaimBecomesTerminal(t *testing.T) {
	f := newPoolFixture(t)
	run := f.queue("confirmed") // no accepted preview
	if rec := f.call(f.h.Claim, f.workerID, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("claim: HTTP %d %s", rec.Code, rec.Body)
	}
	var status string
	if err := f.db.QueryRow(context.Background(), "SELECT status FROM runs WHERE id = $1", run).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("status = %q, %v", status, err)
	}
}

func TestLateStopReportReleasesOnlyItsReservation(t *testing.T) {
	f := newPoolFixture(t)
	run := f.queue("queued")
	preview := f.claim()
	f.exec("UPDATE runs SET status = 'confirmed', approved_at = now() WHERE id = $1", run)
	apply := f.claim()
	if apply.RunType != "apply" || f.released(run) {
		t.Fatalf("apply claim = %+v", apply.RunType)
	}
	f.exec("UPDATE runs SET status = 'canceled', finished_at = now() WHERE id = $1", run)

	report := func(poolID, token string, stopped bool) int {
		body, _ := json.Marshal(map[string]any{"success": false, "container_stopped": stopped, "job_token": token})
		return f.call(f.h.Finish, poolID, run, string(body)).Code
	}
	other := "00000000-0000-0000-0000-000000000001"
	for name, code := range map[string]int{
		"legacy report": report(f.workerID, "", false),
		"not stopped":   report(f.workerID, apply.JobToken, false),
		"preview token": report(f.workerID, preview.JobToken, true),
		"foreign pool":  report(other, apply.JobToken, true),
		"forged token":  report(f.workerID, apply.JobToken+"x", true),
	} {
		if code != http.StatusNotFound || f.released(run) {
			t.Fatalf("%s: HTTP %d released=%v", name, code, f.released(run))
		}
	}
	if code := report(f.workerID, apply.JobToken, true); code != http.StatusNoContent || !f.released(run) {
		t.Fatalf("matching receipt: HTTP %d released=%v", code, f.released(run))
	}
	var status string
	if err := f.db.QueryRow(context.Background(), "SELECT status FROM runs WHERE id = $1", run).Scan(&status); err != nil || status != "canceled" {
		t.Fatalf("status = %q, %v", status, err)
	}
}
