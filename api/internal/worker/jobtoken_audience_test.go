// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/config"
)

// A runner job token carries aud "runner" and must never authenticate an API request:
// JWTMiddleware refuses it through both the Bearer header and ?token=.
func TestIssueJobToken_RefusedByJWTMiddleware(t *testing.T) {
	cfg := &config.Config{
		SecretKey:               "0123456789abcdef0123456789abcdef0123456789abcdef", // 48 characters
		RunnerJobTimeoutMinutes: 30,
	}
	issuer := &RunWorker{cfg: cfg}
	token, err := issuer.issueJobToken("run-1", "stack-1", "preview", jobExpiry(cfg.RunnerJobTimeoutMinutes), false)
	if err != nil {
		t.Fatalf("issueJobToken: %v", err)
	}

	for _, form := range []string{"bearer", "query"} {
		t.Run(form, func(t *testing.T) {
			e := echo.New()
			called := false
			e.GET("/x", func(c echo.Context) error {
				called = true
				return c.NoContent(http.StatusNoContent)
			}, auth.JWTMiddleware(cfg.SecretKey))

			target := "/x"
			if form == "query" {
				target += "?token=" + token
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if form == "bearer" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			if called {
				t.Fatal("next handler was called")
			}
		})
	}
}

func TestIssueJobToken_PhaseAndEffectiveTimeout(t *testing.T) {
	cfg := &config.Config{SecretKey: "test-key", RunnerJobTimeoutMinutes: 30}
	issuer := &RunWorker{cfg: cfg}
	for _, tc := range []struct {
		phase   string
		timeout int
	}{
		{"apply", 240},
		{"preview", 60},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			signed, err := issuer.issueJobToken("run-1", "stack-1", tc.phase, jobExpiry(tc.timeout), false)
			if err != nil {
				t.Fatal(err)
			}
			claims := jwt.MapClaims{}
			_, err = jwt.ParseWithClaims(signed, claims, func(*jwt.Token) (any, error) {
				return []byte(cfg.SecretKey), nil
			}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithAudience("runner"))
			if err != nil {
				t.Fatal(err)
			}
			if claims["phase"] != tc.phase {
				t.Fatalf("phase = %v, want %s", claims["phase"], tc.phase)
			}
			issued, err := claims.GetIssuedAt()
			if err != nil || issued == nil {
				t.Fatalf("invalid issue time: %v", err)
			}
			expires, err := claims.GetExpirationTime()
			if err != nil || expires == nil {
				t.Fatalf("invalid expiry: %v", err)
			}
			want := time.Duration(tc.timeout+5) * time.Minute
			if got := expires.Sub(issued.Time); got != want {
				t.Fatalf("token lifetime = %s, want %s", got, want)
			}
		})
	}
}
