// SPDX-License-Identifier: AGPL-3.0-or-later
package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestConfirmedPulumiDestroyClaim(t *testing.T) {
	ctx := context.Background()
	db := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, db)
	stackID := testutil.InsertStack(t, db, orgID)

	var poolID string
	if err := db.QueryRow(ctx, `
		INSERT INTO worker_pools (org_id, name, token_hash)
		VALUES ($1, 'pulumi-test', 'unused')
		RETURNING id
	`, orgID).Scan(&poolID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "UPDATE stacks SET tool = 'pulumi', worker_pool_id = $1 WHERE id = $2", poolID, stackID); err != nil {
		t.Fatal(err)
	}

	runID := testutil.InsertRun(t, db, stackID, "confirmed", "destroy")
	if _, err := db.Exec(ctx, `UPDATE runs SET worker_pool_id = $1, approved_at = now(), pulumi_dispatch_mode = 'managed',
		  pulumi_dispatch_epoch = 0, pulumi_custom_stack_name = false, planned_commit = repeat('a', 40) WHERE id = $2`, poolID, runID); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(db, &config.Config{SecretKey: "fixture", RunnerJobTimeoutMinutes: 30}, nil, nil, nil, nil, nil)
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/claim", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set("poolID", poolID)
	c.Set("orgID", orgID)
	if err := h.Claim(c); err != nil {
		t.Fatal(err)
	}
	var spec JobSpec
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("claim response HTTP %d: %v", rec.Code, err)
	}
	if spec.RunID != runID || spec.RunType != "apply-destroy" {
		t.Fatalf("claim returned run %q and phase %q, want run %q and apply-destroy", spec.RunID, spec.RunType, runID)
	}

	// A stale image might report success after falling back to preview.
	if _, err := db.Exec(ctx, "UPDATE runs SET status = 'planning' WHERE id = $1", runID); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/finish", strings.NewReader(`{"success":true}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	c = e.NewContext(req, httptest.NewRecorder())
	c.Set("poolID", poolID)
	c.SetParamNames("runID")
	c.SetParamValues(runID)
	if err := h.Finish(c); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow(ctx, "SELECT status FROM runs WHERE id = $1", runID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("preview-only completion status = %q, want failed", status)
	}
}
