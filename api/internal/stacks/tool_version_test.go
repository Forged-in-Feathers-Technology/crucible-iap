// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func jsonCtx(method, body, orgID, id string) (echo.Context, *httptest.ResponseRecorder) {
	e := echo.New()
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set("orgID", orgID)
	c.Set("userID", uuid.New().String())
	if id != "" {
		c.SetParamNames("id")
		c.SetParamValues(id)
	}
	return c, rec
}

func storedToolVersion(t *testing.T, h *Handler, stackID string) string {
	t.Helper()
	var v string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT COALESCE(tool_version,'') FROM stacks WHERE id = $1`, stackID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func patchToolVersion(t *testing.T, h *Handler, orgID, stackID, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	c, rec := jsonCtx(http.MethodPatch, body, orgID, stackID)
	return rec, h.Update(c)
}

func httpCode(err error) int {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	return 0
}

func TestStackToolVersion_PatchLatestRejected(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	stackID := testutil.InsertStack(t, h.pool, orgID)
	if _, err := h.pool.Exec(context.Background(), `UPDATE stacks SET tool_version = '1.9.0' WHERE id = $1`, stackID); err != nil {
		t.Fatal(err)
	}
	_, err := patchToolVersion(t, h, orgID, stackID, `{"tool_version":"latest"}`)
	if httpCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "tool_version: must be") {
		t.Fatalf("want 400 tool_version error, got %v", err)
	}
	if got := storedToolVersion(t, h, stackID); got != "1.9.0" {
		t.Fatalf("row changed to %q", got)
	}
}

func TestStackToolVersion_PatchValidStored(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	stackID := testutil.InsertStack(t, h.pool, orgID)
	rec, err := patchToolVersion(t, h, orgID, stackID, `{"tool_version":"1.10.0-rc1"}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %v", rec.Code, err)
	}
	if got := storedToolVersion(t, h, stackID); got != "1.10.0-rc1" {
		t.Fatalf("stored %q", got)
	}
}

func TestStackToolVersion_PatchEmptyClears(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	stackID := testutil.InsertStack(t, h.pool, orgID)
	if _, err := h.pool.Exec(context.Background(), `UPDATE stacks SET tool_version = '1.9.0' WHERE id = $1`, stackID); err != nil {
		t.Fatal(err)
	}
	rec, err := patchToolVersion(t, h, orgID, stackID, `{"tool_version":""}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %v", rec.Code, err)
	}
	if got := storedToolVersion(t, h, stackID); got != "" {
		t.Fatalf("not cleared: %q", got)
	}
}

func TestStackToolVersion_CreateStoresValid(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	c, rec := jsonCtx(http.MethodPost,
		`{"name":"tv-create","repo_url":"https://example.com/r.git","tool_version":"1.9.0"}`, orgID, "")
	c.Set("userID", testutil.InsertUser(t, h.pool))
	if err := h.Create(c); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d %v", rec.Code, err)
	}
	if !strings.Contains(rec.Body.String(), `"tool_version":"1.9.0"`) {
		t.Fatalf("response lacks tool_version: %s", rec.Body.String())
	}
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM stacks WHERE org_id = $1 AND tool_version = '1.9.0'`, orgID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored rows=%d err=%v", n, err)
	}
}

func TestStackToolVersion_CreateRejectsShellChars(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	c, _ := jsonCtx(http.MethodPost,
		`{"name":"tv-bad","repo_url":"https://example.com/r.git","tool_version":"1.9.0 ; id"}`, orgID, "")
	if err := h.Create(c); httpCode(err) != http.StatusBadRequest {
		t.Fatalf("want 400, got %v", err)
	}
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM stacks WHERE org_id = $1`, orgID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows inserted=%d err=%v", n, err)
	}
}

func TestStackToolVersion_LegacyInvalidUntouched(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	orgID := testutil.InsertOrg(t, h.pool)
	stackID := testutil.InsertStack(t, h.pool, orgID)
	if _, err := h.pool.Exec(context.Background(), `UPDATE stacks SET tool_version = 'latest' WHERE id = $1`, stackID); err != nil {
		t.Fatal(err)
	}
	rec, err := patchToolVersion(t, h, orgID, stackID, `{"name":"renamed"}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %v", rec.Code, err)
	}
	if got := storedToolVersion(t, h, stackID); got != "latest" {
		t.Fatalf("legacy value rewritten to %q", got)
	}
}
