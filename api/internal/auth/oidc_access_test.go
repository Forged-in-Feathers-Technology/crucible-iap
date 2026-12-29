// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// fakeIdP serves discovery, keys and a token endpoint. Set claims before each login.
type fakeIdP struct {
	srv    *httptest.Server
	claims jwt.MapClaims
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	send := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		send(w, map[string]any{
			"issuer":                                p.srv.URL,
			"authorization_endpoint":                p.srv.URL + "/authorize",
			"token_endpoint":                        p.srv.URL + "/token",
			"jwks_uri":                              p.srv.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		send(w, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		claims := jwt.MapClaims{
			"iss": p.srv.URL, "aud": "crucible", "name": "IdP User",
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		}
		for k, v := range p.claims {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Error(err)
		}
		send(w, map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": raw})
	})
	return p
}

func (p *fakeIdP) handler(pool *pgxpool.Pool) *Handler {
	cfg := testConfig()
	cfg.OIDCIssuerURL = p.srv.URL
	cfg.OIDCClientID = "crucible"
	cfg.OIDCClientSecret = "s"
	cfg.OIDCRedirectURL = "http://localhost/auth/callback"
	return NewHandler(cfg, pool)
}

// login runs the callback with the given claims and returns the HTTP status.
func (p *fakeIdP) login(t *testing.T, h *Handler, claims jwt.MapClaims) int {
	t.Helper()
	p.claims = claims
	req := httptest.NewRequest(http.MethodGet, "/auth/callback?state=s&code=c", nil)
	req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "s"})
	req.AddCookie(&http.Cookie{Name: "oauth_pkce", Value: "v"})
	rec := httptest.NewRecorder()
	err := h.Callback(echo.New().NewContext(req, rec))
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	if err != nil {
		t.Fatalf("Callback: %v", err)
	}
	return rec.Code
}

func newEmail(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	email := "oidc-" + uuid.NewString() + "@example.invalid"
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE id IN (SELECT om.org_id FROM organization_members om JOIN users u ON u.id = om.user_id WHERE u.email = $1 AND om.org_id IN (SELECT id FROM organizations WHERE slug LIKE 'personal-%'))`, email)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE email = $1`, email)
	})
	return email
}

func memberRole(t *testing.T, pool *pgxpool.Pool, orgID, email string) string {
	t.Helper()
	var role string
	_ = pool.QueryRow(context.Background(), `
		SELECT om.role FROM organization_members om JOIN users u ON u.id = om.user_id
		WHERE om.org_id = $1 AND u.email = $2`, orgID, email).Scan(&role)
	return role
}

func mapGroup(t *testing.T, pool *pgxpool.Pool, orgID, group, role string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO org_sso_group_maps (org_id, group_claim, role) VALUES ($1, $2, $3)`,
		orgID, group, role); err != nil {
		t.Fatalf("map group: %v", err)
	}
}

func TestCallback_RejectsUntrustedEmail(t *testing.T) {
	pool := testutil.Pool(t)
	p := newFakeIdP(t)
	h := p.handler(pool)
	for name, claims := range map[string]jwt.MapClaims{
		"empty":           {"sub": "1", "email": ""},
		"missing":         {"sub": "1"},
		"unverified bool": {"sub": "1", "email": newEmail(t, pool), "email_verified": false},
		"unverified text": {"sub": "1", "email": newEmail(t, pool), "email_verified": "false"},
	} {
		if got := p.login(t, h, claims); got != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", name, got)
		}
	}
}

func TestCallback_BindsAccountToSubject(t *testing.T) {
	pool := testutil.Pool(t)
	p := newFakeIdP(t)
	h := p.handler(pool)
	email := newEmail(t, pool)
	sub := uuid.NewString()

	if got := p.login(t, h, jwt.MapClaims{"sub": sub, "email": email}); got >= 400 {
		t.Fatalf("first login: status %d", got)
	}
	if got := p.login(t, h, jwt.MapClaims{"sub": uuid.NewString(), "email": email}); got != http.StatusForbidden {
		t.Fatalf("other subject, same email: status = %d, want 403", got)
	}
	// The same person whose address changed at the IdP keeps their account.
	if got := p.login(t, h, jwt.MapClaims{"sub": sub, "email": newEmail(t, pool)}); got >= 400 {
		t.Fatalf("same subject, new email: status %d", got)
	}
	var stored string
	if err := pool.QueryRow(context.Background(), `SELECT email FROM users WHERE oidc_subject = $1`, sub).Scan(&stored); err != nil || stored != email {
		t.Fatalf("stored email = %q (%v), want %q", stored, err, email)
	}
}

func TestCallback_RemovesMembershipWhenGroupIsGone(t *testing.T) {
	pool := testutil.Pool(t)
	p := newFakeIdP(t)
	h := p.handler(pool)
	email := newEmail(t, pool)
	sub := uuid.NewString()
	mapped, manual := testutil.InsertOrg(t, pool), testutil.InsertOrg(t, pool)
	group := "g-" + uuid.NewString()
	mapGroup(t, pool, mapped, group, "admin")

	claims := jwt.MapClaims{"sub": sub, "email": email, "groups": []string{group}}
	p.login(t, h, claims)
	if got := memberRole(t, pool, mapped, email); got != "admin" {
		t.Fatalf("mapped role = %q, want admin", got)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO organization_members (org_id, user_id, role)
		SELECT $1, id, 'member' FROM users WHERE email = $2`, manual, email); err != nil {
		t.Fatal(err)
	}

	delete(claims, "groups")
	p.login(t, h, claims)
	if got := memberRole(t, pool, mapped, email); got != "" {
		t.Errorf("mapped membership still %q after group removal", got)
	}
	if got := memberRole(t, pool, manual, email); got != "member" {
		t.Errorf("manual membership = %q, want member", got)
	}
}

func TestCallback_UnverifiedEmailCanBeAllowed(t *testing.T) {
	pool := testutil.Pool(t)
	p := newFakeIdP(t)
	h := p.handler(pool)
	h.cfg.OIDCAllowUnverifiedEmail = true
	claims := jwt.MapClaims{"sub": uuid.NewString(), "email": newEmail(t, pool), "email_verified": false}
	if got := p.login(t, h, claims); got != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want redirect", got)
	}
}
