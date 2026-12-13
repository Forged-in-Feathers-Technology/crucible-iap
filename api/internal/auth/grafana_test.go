// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// findCookie returns the last Set-Cookie with the given name from rec, or nil.
func findCookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	var found *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == name {
			found = ck
		}
	}
	return found
}

func TestSetGrafanaCookie_Attributes(t *testing.T) {
	cases := []struct {
		name       string
		env        string
		wantSecure bool
	}{
		{"production", "production", true},
		{"development", "development", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Env: tc.env, SecretKey: testSecret}
			h := NewHandler(cfg, nil)
			e := echo.New()
			rec := httptest.NewRecorder()
			c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

			h.setGrafanaCookie(c, "user-1")

			ck := findCookie(rec, "crucible_grafana")
			if ck == nil {
				t.Fatal("crucible_grafana not set")
			}
			if ck.Path != "/grafana" || ck.MaxAge != 900 || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
				t.Fatalf("attributes = path %q maxage %d httponly %v samesite %v", ck.Path, ck.MaxAge, ck.HttpOnly, ck.SameSite)
			}
			if ck.Secure != tc.wantSecure {
				t.Fatalf("Secure = %v, want %v", ck.Secure, tc.wantSecure)
			}
			if !h.verifyGrafanaToken(ck.Value) {
				t.Fatal("cookie value does not verify as a gate token")
			}

			rec = httptest.NewRecorder()
			c = e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
			h.clearGrafanaCookie(c)
			cleared := findCookie(rec, "crucible_grafana")
			if cleared == nil || cleared.Value != "" || cleared.MaxAge >= 0 || cleared.Path != "/grafana" {
				t.Fatalf("clear cookie = %+v", cleared)
			}
		})
	}
}

func TestLogout_ClearsBothCookies(t *testing.T) {
	h := NewHandler(testConfig(), nil)
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/auth/logout", nil), rec)

	if err := h.Logout(c); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	for _, name := range []string{"crucible_grafana", "crucible_refresh"} {
		ck := findCookie(rec, name)
		if ck == nil || ck.Value != "" || ck.MaxAge >= 0 {
			t.Fatalf("%s not expired: %+v", name, ck)
		}
	}
}

// newDBUser creates a user through upsertUser and registers cleanup.
func newDBUser(t *testing.T, h *Handler) (userID, orgID, email string) {
	t.Helper()
	ctx := context.Background()
	email = "grafana-" + uuid.NewString() + "@example.invalid"
	userID, orgID, err := h.upsertUser(ctx, email, "Grafana Test", "")
	if err != nil {
		t.Fatalf("upsertUser: %v", err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
		_, _ = h.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	return userID, orgID, email
}

// gateSubject returns the Subject of a gate token that verifies, failing the test otherwise.
func gateSubject(t *testing.T, h *Handler, raw string) string {
	t.Helper()
	if !h.verifyGrafanaToken(raw) {
		t.Fatal("gate cookie does not verify")
	}
	rc := &jwt.RegisteredClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, rc); err != nil {
		t.Fatalf("parse gate token: %v", err)
	}
	return rc.Subject
}

func TestLocalLogin_SetsGrafanaCookie(t *testing.T) {
	pool := testutil.Pool(t)
	cfg := testConfig()
	email := "local-" + uuid.NewString() + "@example.invalid"
	cfg.LocalAuthEnabled = true
	cfg.LocalAuthEmail = email
	cfg.LocalAuthPassword = "correct-horse-battery-staple"
	h := NewHandler(cfg, pool)

	e := echo.New()
	body := `{"email":"` + email + `","password":"` + cfg.LocalAuthPassword + `"}`
	req := httptest.NewRequest(http.MethodPost, "/auth/local", strings.NewReader(body))
	req.Header.Set("Content-Type", echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := h.LocalLogin(e.NewContext(req, rec)); err != nil {
		t.Fatalf("LocalLogin: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE id IN (SELECT org_id FROM organization_members WHERE user_id IN (SELECT id FROM users WHERE email = $1))`, email)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE email = $1`, email)
	})

	var userID string
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users WHERE email = $1`, email).Scan(&userID); err != nil {
		t.Fatalf("lookup user: %v", err)
	}
	ck := findCookie(rec, "crucible_grafana")
	if ck == nil {
		t.Fatal("crucible_grafana not set by LocalLogin")
	}
	if got := gateSubject(t, h, ck.Value); got != userID {
		t.Fatalf("gate subject = %q, want %q", got, userID)
	}
}

func TestRefresh_ReissuesGrafanaCookie(t *testing.T) {
	pool := testutil.Pool(t)
	h := NewHandler(testConfig(), pool)
	userID, _, _ := newDBUser(t, h)

	refresh, err := h.issueRefreshToken(userID)
	if err != nil {
		t.Fatalf("issueRefreshToken: %v", err)
	}
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: "crucible_refresh", Value: refresh})
	rec := httptest.NewRecorder()
	if err := h.Refresh(e.NewContext(req, rec)); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	ck := findCookie(rec, "crucible_grafana")
	if ck == nil {
		t.Fatal("crucible_grafana not reissued by Refresh")
	}
	if got := gateSubject(t, h, ck.Value); got != userID {
		t.Fatalf("gate subject = %q, want %q", got, userID)
	}
	if time.Duration(ck.MaxAge)*time.Second != 15*time.Minute {
		t.Fatalf("MaxAge = %d", ck.MaxAge)
	}
}
