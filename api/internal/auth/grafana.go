// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
)

const (
	grafanaCookieName = "crucible_grafana"
	grafanaCookiePath = "/grafana"
	grafanaAudience   = "grafana"
	grafanaTokenTTL   = 15 * time.Minute
	grafanaKeyLabel   = "crucible/grafana-gate/v1"
	grafanaMaxPathLen = 2048
	grafanaFallback   = "/grafana/"
)

// deriveGrafanaKey derives the gate-token signing key from the instance secret, so a
// gate token can never verify as an access, refresh or runner token (D-03).
func deriveGrafanaKey(secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(grafanaKeyLabel))
	return mac.Sum(nil)
}

// issueGrafanaToken signs a Grafana-only JWT; it carries no email, org or role (D-02).
func (h *Handler) issueGrafanaToken(userID string) (string, error) {
	now := time.Now()
	claims := jwt.RegisteredClaims{
		Subject:   userID,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(grafanaTokenTTL)),
		Issuer:    "crucible",
		Audience:  []string{grafanaAudience},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.grafanaKey)
}

// verifyGrafanaToken reports whether raw is an unexpired gate token signed with the derived key.
func (h *Handler) verifyGrafanaToken(raw string) bool {
	rc := &jwt.RegisteredClaims{}
	_, err := jwt.ParseWithClaims(raw, rc, func(*jwt.Token) (any, error) {
		return h.grafanaKey, nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithAudience(grafanaAudience),
		jwt.WithIssuer("crucible"), jwt.WithExpirationRequired())
	return err == nil && rc.Subject != ""
}

// setGrafanaCookie hands the browser its Grafana-only session cookie. A signing failure is
// logged and swallowed: a Grafana problem must never fail a login.
func (h *Handler) setGrafanaCookie(c echo.Context, userID string) {
	token, err := h.issueGrafanaToken(userID)
	if err != nil {
		slog.Error("auth: grafana cookie not issued", "err", err)
		return
	}
	c.SetCookie(&http.Cookie{
		Name:     grafanaCookieName,
		Value:    token,
		Path:     grafanaCookiePath,
		MaxAge:   int(grafanaTokenTTL / time.Second),
		HttpOnly: true,
		Secure:   !h.cfg.IsDev(),
		SameSite: http.SameSiteStrictMode,
	})
}

// clearGrafanaCookie expires the gate cookie with the same attributes it was set with.
func (h *Handler) clearGrafanaCookie(c echo.Context) {
	c.SetCookie(&http.Cookie{
		Name:     grafanaCookieName,
		Value:    "",
		Path:     grafanaCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !h.cfg.IsDev(),
		SameSite: http.SameSiteStrictMode,
	})
}

// GrafanaCheck is the reverse proxy's forward-auth target for /grafana/*: 204 with a valid
// gate cookie, a login redirect for browser navigations, 401 JSON for everything else.
// It runs once per Grafana asset, so it never queries the database or writes an audit record.
func (h *Handler) GrafanaCheck(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if ck, err := c.Cookie(grafanaCookieName); err == nil && ck.Value != "" && h.verifyGrafanaToken(ck.Value) {
		return c.NoContent(http.StatusNoContent)
	}
	r := c.Request()
	if r.Header.Get("Sec-Fetch-Dest") == "document" || r.Header.Get("Sec-Fetch-Mode") == "navigate" {
		return c.Redirect(http.StatusFound, h.grafanaLoginURL(r.Header.Get("X-Forwarded-Uri")))
	}
	return c.JSON(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

// grafanaLoginURL builds the absolute sign-in URL (Traefik resolves a relative Location
// against the auth server, RESEARCH Pitfall 3); the base comes from config, never a header.
func (h *Handler) grafanaLoginURL(forwardedURI string) string {
	base := h.cfg.UIBaseURL
	if base == "" {
		base = h.cfg.BaseURL
	}
	base = strings.TrimRight(base, "/")
	return base + "/login?next=" + url.QueryEscape(safeGrafanaPath(forwardedURI))
}

// safeGrafanaPath confines the post-login destination to /grafana or below, because
// X-Forwarded-Uri is attacker-controllable on a direct hit of the check endpoint (D-06).
func safeGrafanaPath(raw string) string {
	if !grafanaPathAllowed(raw) {
		return grafanaFallback
	}
	return raw
}

func grafanaPathAllowed(raw string) bool {
	if len(raw) > grafanaMaxPathLen || hasUnsafeBytes(raw) || strings.Contains(raw, "//") {
		return false
	}
	path, _, _ := strings.Cut(raw, "?")
	if path != "/grafana" && !strings.HasPrefix(path, "/grafana/") {
		return false
	}
	return grafanaSegmentsSafe(path)
}

// grafanaSegmentsSafe rejects dot segments, encoded slashes and backslashes, in the path
// as sent and after percent-decoding.
func grafanaSegmentsSafe(path string) bool {
	lower := strings.ToLower(path)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return false
	}
	unescaped, err := url.PathUnescape(path)
	if err != nil || hasUnsafeBytes(unescaped) || strings.Contains(unescaped, "//") {
		return false
	}
	return !hasDotSegment(path) && !hasDotSegment(unescaped)
}

func hasDotSegment(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// hasUnsafeBytes reports a backslash or a control character (below 0x20, or 0x7f).
func hasUnsafeBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b == 0x7f || b == '\\' {
			return true
		}
	}
	return false
}
