// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/ponack/crucible-iap/internal/config"
)

// newRealIPEcho returns an echo instance wired like server.New with a /ip
// route that echoes c.RealIP().
func newRealIPEcho(cfg *config.Config) *echo.Echo {
	e := echo.New()
	e.IPExtractor = newRealIPExtractor(cfg)
	e.GET("/ip", func(c echo.Context) error {
		return c.String(http.StatusOK, c.RealIP())
	})
	return e
}

// realIPFor serves one request and returns the address c.RealIP() reported.
// RemoteAddr is always set explicitly: the httptest default (192.0.2.1) is not
// a trusted proxy.
func realIPFor(t *testing.T, e *echo.Echo, peer, xff string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = peer
	if xff != "" {
		req.Header.Set(echo.HeaderXForwardedFor, xff)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

func TestRealIP_TrustedProxyForwardsClient(t *testing.T) {
	e := newRealIPEcho(&config.Config{})
	if got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("RealIP = %q, want 198.51.100.7", got)
	}
}

func TestRealIP_AppendedSpoofUsesRightmostUntrusted(t *testing.T) {
	e := newRealIPEcho(&config.Config{})
	if got := realIPFor(t, e, "172.18.0.5:41000", "1.2.3.4, 198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("RealIP = %q, want 198.51.100.7 (client-supplied 1.2.3.4 must be skipped)", got)
	}
}

func TestRealIP_UntrustedPeerHeaderIgnored(t *testing.T) {
	e := newRealIPEcho(&config.Config{})
	if got := realIPFor(t, e, "203.0.113.9:5000", "198.51.100.7"); got != "203.0.113.9" {
		t.Errorf("RealIP = %q, want the peer 203.0.113.9", got)
	}
}

func TestRealIP_NoHeaderUsesPeer(t *testing.T) {
	e := newRealIPEcho(&config.Config{})
	if got := realIPFor(t, e, "172.18.0.5:41000", ""); got != "172.18.0.5" {
		t.Errorf("RealIP = %q, want the peer 172.18.0.5", got)
	}
}

// TestRateLimit_PerClientBehindProxy proves that, behind a trusted proxy, each
// client has its own bucket: client A exhausts the burst of 5 and is rejected on
// the 6th request while client B is unaffected.
func TestRateLimit_PerClientBehindProxy(t *testing.T) {
	e := echo.New()
	e.IPExtractor = newRealIPExtractor(&config.Config{})
	e.GET("/limited", func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	}, newRateLimiter(10.0/60, 5))

	status := func(xff string) int {
		req := httptest.NewRequest(http.MethodGet, "/limited", nil)
		req.RemoteAddr = "172.18.0.5:41000"
		req.Header.Set(echo.HeaderXForwardedFor, xff)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := 1; i <= 5; i++ {
		if got := status("198.51.100.1"); got != http.StatusOK {
			t.Fatalf("client A request %d = %d, want 200", i, got)
		}
	}
	if got := status("198.51.100.1"); got != http.StatusTooManyRequests {
		t.Errorf("client A request 6 = %d, want 429", got)
	}
	if got := status("198.51.100.2"); got != http.StatusOK {
		t.Errorf("client B request 1 = %d, want 200 (separate bucket)", got)
	}
}
