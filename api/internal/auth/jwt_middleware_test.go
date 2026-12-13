// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef" // 48 characters

func testConfig() *config.Config {
	return &config.Config{Env: "development", SecretKey: testSecret, RunnerJobTimeoutMinutes: 30}
}

// callJWTMiddleware sends one request through JWTMiddleware(secret) and reports the
// status code and whether the protected handler ran. form is "bearer" or "query".
func callJWTMiddleware(t *testing.T, secret, form, token string) (int, bool) {
	t.Helper()
	e := echo.New()
	called := false
	e.GET("/x", func(c echo.Context) error {
		called = true
		return c.String(http.StatusOK, "ok")
	}, JWTMiddleware(secret))

	target := "/x"
	if form == "query" {
		target += "?token=" + url.QueryEscape(token)
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if form == "bearer" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code, called
}

func signHS256(t *testing.T, claims jwt.Claims, key []byte) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func TestJWTMiddleware_AccessTokenPasses(t *testing.T) {
	// Exactly the shape issueAccessToken builds: no Audience.
	claims := &Claims{
		UserID: "user-1", OrgID: "org-1", Email: "a@example.invalid", Name: "A",
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(15 * time.Minute)),
			Issuer:    "crucible",
		},
	}
	token := signHS256(t, claims, []byte(testSecret))

	for _, form := range []string{"bearer", "query"} {
		t.Run(form, func(t *testing.T) {
			e := echo.New()
			var gotUser, gotOrg any
			e.GET("/x", func(c echo.Context) error {
				gotUser, gotOrg = c.Get("userID"), c.Get("orgID")
				return c.NoContent(http.StatusNoContent)
			}, JWTMiddleware(testSecret))
			target := "/x"
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if form == "query" {
				req = httptest.NewRequest(http.MethodGet, target+"?token="+url.QueryEscape(token), nil)
			} else {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204", rec.Code)
			}
			if gotUser != "user-1" || gotOrg != "org-1" {
				t.Fatalf("context userID/orgID = %v/%v", gotUser, gotOrg)
			}
		})
	}
}

func TestJWTMiddleware_RealAccessTokenPasses(t *testing.T) {
	pool := testutil.Pool(t)
	h := NewHandler(testConfig(), pool)
	ctx := context.Background()

	email := "jwt-mw-" + uuid.NewString() + "@example.invalid"
	userID, orgID, err := h.upsertUser(ctx, email, "JWT MW", "")
	if err != nil {
		t.Fatalf("upsertUser: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})

	token, err := h.issueAccessToken(ctx, userID, orgID, email, "JWT MW")
	if err != nil {
		t.Fatalf("issueAccessToken: %v", err)
	}

	for _, form := range []string{"bearer", "query"} {
		t.Run(form, func(t *testing.T) {
			e := echo.New()
			var gotUser any
			e.GET("/x", func(c echo.Context) error {
				gotUser = c.Get("userID")
				return c.NoContent(http.StatusNoContent)
			}, JWTMiddleware(testSecret))
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if form == "query" {
				req = httptest.NewRequest(http.MethodGet, "/x?token="+url.QueryEscape(token), nil)
			} else {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204", rec.Code)
			}
			if gotUser != userID {
				t.Fatalf("userID = %v, want %s", gotUser, userID)
			}
		})
	}
}

func TestJWTMiddleware_RejectsAudienceTokens(t *testing.T) {
	h := NewHandler(testConfig(), nil)
	secret := []byte(testSecret)

	refresh, err := h.issueRefreshToken("user-1")
	if err != nil {
		t.Fatalf("issueRefreshToken: %v", err)
	}
	gate, err := h.issueGrafanaToken("user-1")
	if err != nil {
		t.Fatalf("issueGrafanaToken: %v", err)
	}

	// An audience rule test, not a key test: signed with the raw SecretKey.
	grafanaRawKey := signHS256(t, jwt.RegisteredClaims{
		Subject:   "user-1",
		Issuer:    "crucible",
		Audience:  []string{"grafana"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}, secret)

	// A Claims-shaped token with a valid uid, so only the aud tells it from an access token.
	uidWithAud := signHS256(t, &Claims{
		UserID: "user-1", OrgID: "org-1",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "crucible",
			Audience:  []string{"anything-at-all"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
	}, secret)

	runner := signHS256(t, jwt.MapClaims{
		"run_id": "run-1", "stack_id": "stack-1", "iss": "crucible",
		"aud": []string{"runner"},
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	}, secret)

	// OIDC-provider shape: ES256, cloud audience.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	es256, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
		Subject:   "run:abc",
		Issuer:    "https://crucible.example.invalid",
		Audience:  []string{"sts.amazonaws.com"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}).SignedString(ecKey)
	if err != nil {
		t.Fatalf("sign es256: %v", err)
	}

	tokens := []struct{ name, token string }{
		{"refresh", refresh},
		{"gate", gate},
		{"grafana_aud_raw_key", grafanaRawKey},
		{"uid_with_arbitrary_aud", uidWithAud},
		{"runner_shape", runner},
		{"es256_oidc_provider", es256},
	}
	for _, tc := range tokens {
		for _, form := range []string{"bearer", "query"} {
			t.Run(tc.name+"_"+form, func(t *testing.T) {
				code, called := callJWTMiddleware(t, testSecret, form, tc.token)
				if code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401", code)
				}
				if called {
					t.Fatal("next handler was called")
				}
			})
		}
	}
}
