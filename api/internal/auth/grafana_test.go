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

func TestVerifyGrafanaToken_RejectsForeignTokens(t *testing.T) {
	h := NewHandler(testConfig(), nil)
	secret := []byte(testSecret)
	now := time.Now()
	valid := func() jwt.RegisteredClaims {
		return jwt.RegisteredClaims{
			Subject:   "user-1",
			Issuer:    "crucible",
			Audience:  []string{"grafana"},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		}
	}
	with := func(mod func(*jwt.RegisteredClaims)) jwt.RegisteredClaims {
		c := valid()
		mod(&c)
		return c
	}
	sign := func(method jwt.SigningMethod, claims jwt.Claims, key any) string {
		s, err := jwt.NewWithClaims(method, claims).SignedString(key)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		return s
	}

	fresh, err := h.issueGrafanaToken("user-1")
	if err != nil {
		t.Fatalf("issueGrafanaToken: %v", err)
	}
	refresh, err := h.issueRefreshToken("user-1")
	if err != nil {
		t.Fatalf("issueRefreshToken: %v", err)
	}
	access := signHS256(t, &Claims{
		UserID: "user-1", OrgID: "org-1",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "crucible", ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
	}, secret)
	runner := signHS256(t, jwt.MapClaims{
		"run_id": "run-1", "iss": "crucible", "aud": []string{"runner"},
		"exp": now.Add(time.Hour).Unix(),
	}, secret)

	cases := []struct {
		name  string
		token string
		want  bool
	}{
		{"fresh_gate_token", fresh, true},
		{"expired", signHS256(t, with(func(c *jwt.RegisteredClaims) {
			c.ExpiresAt = jwt.NewNumericDate(now.Add(-time.Minute))
		}), h.grafanaKey), false},
		{"no_expiry", signHS256(t, with(func(c *jwt.RegisteredClaims) { c.ExpiresAt = nil }), h.grafanaKey), false},
		{"raw_secret_key", signHS256(t, valid(), secret), false},
		{"access_token", access, false},
		{"refresh_token", refresh, false},
		{"runner_token", runner, false},
		{"wrong_audience", signHS256(t, with(func(c *jwt.RegisteredClaims) {
			c.Audience = []string{"refresh"}
		}), h.grafanaKey), false},
		{"hs512", sign(jwt.SigningMethodHS512, valid(), h.grafanaKey), false},
		{"alg_none", sign(jwt.SigningMethodNone, valid(), jwt.UnsafeAllowNoneSignatureType), false},
		{"empty_subject", signHS256(t, with(func(c *jwt.RegisteredClaims) { c.Subject = "" }), h.grafanaKey), false},
		{"wrong_issuer", signHS256(t, with(func(c *jwt.RegisteredClaims) { c.Issuer = "someone-else" }), h.grafanaKey), false},
		{"garbage", "not.a.jwt", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.verifyGrafanaToken(tc.token); got != tc.want {
				t.Fatalf("verifyGrafanaToken = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGrafanaCheck_Verdicts(t *testing.T) {
	newHandler := func(uiBase string) *Handler {
		cfg := testConfig()
		cfg.BaseURL = "http://crucible.test"
		cfg.UIBaseURL = uiBase
		return NewHandler(cfg, nil)
	}
	h := newHandler("")
	valid, err := h.issueGrafanaToken("user-1")
	if err != nil {
		t.Fatalf("issueGrafanaToken: %v", err)
	}
	expired := signHS256(t, jwt.RegisteredClaims{
		Subject: "user-1", Issuer: "crucible", Audience: []string{"grafana"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	}, h.grafanaKey)

	const loginNext = "/login?next=%2Fgrafana%2Fd%2Fx%3Fy%3D1"
	cases := []struct {
		name         string
		h            *Handler
		cookie       string
		headers      map[string]string
		wantCode     int
		wantLocation string
		wantBody     string
	}{
		{name: "valid_cookie", h: h, cookie: valid, wantCode: http.StatusNoContent},
		{name: "no_cookie_api_request", h: h, wantCode: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
		{
			name: "no_cookie_fetch_dest_document", h: h,
			headers:  map[string]string{"Sec-Fetch-Dest": "document", "X-Forwarded-Uri": "/grafana/d/x?y=1"},
			wantCode: http.StatusFound, wantLocation: "http://crucible.test" + loginNext,
		},
		{
			name: "no_cookie_fetch_mode_navigate", h: h,
			headers:  map[string]string{"Sec-Fetch-Mode": "navigate", "X-Forwarded-Uri": "/grafana/d/x?y=1"},
			wantCode: http.StatusFound, wantLocation: "http://crucible.test" + loginNext,
		},
		{
			name: "ui_base_url_wins", h: newHandler("https://ui.crucible.test/"),
			headers:  map[string]string{"Sec-Fetch-Dest": "document", "X-Forwarded-Uri": "/grafana/d/x?y=1"},
			wantCode: http.StatusFound, wantLocation: "https://ui.crucible.test" + loginNext,
		},
		{
			name: "expired_cookie_on_navigation", h: h, cookie: expired,
			headers:  map[string]string{"Sec-Fetch-Dest": "document", "X-Forwarded-Uri": "/grafana/d/x?y=1"},
			wantCode: http.StatusFound, wantLocation: "http://crucible.test" + loginNext,
		},
		{name: "expired_cookie_api_request", h: h, cookie: expired, wantCode: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
		{
			name: "hostile_forwarded_uri", h: h,
			headers:  map[string]string{"Sec-Fetch-Dest": "document", "X-Forwarded-Uri": "//evil.example/x"},
			wantCode: http.StatusFound, wantLocation: "http://crucible.test/login?next=%2Fgrafana%2F",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(http.MethodGet, "/auth/grafana-check", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "crucible_grafana", Value: tc.cookie})
			}
			rec := httptest.NewRecorder()
			if err := tc.h.GrafanaCheck(e.NewContext(req, rec)); err != nil {
				t.Fatalf("GrafanaCheck: %v", err)
			}
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if got := rec.Header().Get("Location"); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
			if body := strings.TrimSpace(rec.Body.String()); body != tc.wantBody {
				t.Fatalf("body = %q, want %q", body, tc.wantBody)
			}
		})
	}
}

func TestSafeGrafanaPath_Table(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"protocol_relative", "//evil.example", "/grafana/"},
		{"absolute_url", "https://evil.example", "/grafana/"},
		{"prefix_lookalike", "/grafanax", "/grafana/"},
		{"double_slash_inside", "/grafana//evil", "/grafana/"},
		{"dot_dot", "/grafana/../api/v1", "/grafana/"},
		{"encoded_dot_dot", "/grafana/%2e%2e/x", "/grafana/"},
		{"encoded_slash", "/grafana/%2fevil", "/grafana/"},
		{"encoded_backslash", "/grafana/%5cevil", "/grafana/"},
		{"backslash", "/grafana\\evil", "/grafana/"},
		{"control_character", "/grafana/\x01x", "/grafana/"},
		{"newline", "/grafana/x\ny", "/grafana/"},
		{"too_long", "/grafana/" + strings.Repeat("a", 3000), "/grafana/"},
		{"empty", "", "/grafana/"},
		{"other_app_path", "/api/v1/stacks", "/grafana/"},
		{"bare_grafana_kept", "/grafana", "/grafana"},
		{"trailing_slash_kept", "/grafana/", "/grafana/"},
		{"dashboard_with_query_kept", "/grafana/d/x?y=1", "/grafana/d/x?y=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeGrafanaPath(tc.in); got != tc.want {
				t.Fatalf("safeGrafanaPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
