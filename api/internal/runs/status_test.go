// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func statusRoute(t *testing.T, h *Handler) *echo.Echo {
	t.Helper()
	endpoint, ok := any(h).(interface{ RunStatus(echo.Context) error })
	if !ok {
		t.Fatal("RunStatus endpoint is missing")
	}
	e := echo.New()
	e.GET("/runs/:id/status", endpoint.RunStatus, auth.RunnerAuthMiddleware("status-test-key"))
	return e
}
func statusJobToken(t *testing.T, runID string) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"run_id": runID, "aud": "runner", "exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString([]byte("status-test-key"))
	if err != nil {
		t.Fatal(err)
	}
	return token
}
func TestRunStatus_ScopedToToken(t *testing.T) {
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	a := testutil.InsertRun(t, pool, stack, "planning", "tracked")
	b := testutil.InsertRun(t, pool, stack, "failed", "tracked")
	e := statusRoute(t, &Handler{pool: pool})
	for _, tc := range []struct {
		name, id, token string
		code            int
	}{
		{"own", a, statusJobToken(t, a), 200}, {"other", b, statusJobToken(t, a), 403}, {"no_token", a, "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/runs/"+tc.id+"/status", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if rec.Code == 200 {
				var body map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body) != 1 || body["status"] != "planning" {
					t.Fatalf("body=%s err=%v", rec.Body.String(), err)
				}
			} else if strings.Contains(rec.Body.String(), "failed") {
				t.Fatal("other run status disclosed")
			}
		})
	}
}
func TestRunStatus_DeletedRun(t *testing.T) {
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	id := testutil.InsertRun(t, pool, stack, "canceled", "tracked")
	if _, err := pool.Exec(context.Background(), "DELETE FROM runs WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	e := statusRoute(t, &Handler{pool: pool})
	req := httptest.NewRequest(http.MethodGet, "/runs/"+id+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+statusJobToken(t, id))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"status":"canceled"}` {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
func TestRunStatus_DatabaseFailure(t *testing.T) {
	pool := testutil.Pool(t)
	pool.Close()
	e := statusRoute(t, &Handler{pool: pool})
	id := "09fb340f-9169-4538-bbe1-754eeb59f9a0"
	req := httptest.NewRequest(http.MethodGet, "/runs/"+id+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+statusJobToken(t, id))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != `{"message":"failed to load run status"}` {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
