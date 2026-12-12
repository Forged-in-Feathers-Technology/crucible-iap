// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/testutil"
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

func TestTrustedProxies_RangeBoundaries(t *testing.T) {
	e := newRealIPEcho(&config.Config{TrustedProxies: "203.0.113.0/24"})
	tests := []struct {
		peer string
		want string
	}{
		{"203.0.113.0:1000", "198.51.100.7"},   // first address of the range
		{"203.0.113.255:1000", "198.51.100.7"}, // last address of the range
		{"203.0.112.255:1000", "203.0.112.255"},
		{"203.0.114.0:1000", "203.0.114.0"},
	}
	for _, tc := range tests {
		if got := realIPFor(t, e, tc.peer, "198.51.100.7"); got != tc.want {
			t.Errorf("peer %s: RealIP = %q, want %q", tc.peer, got, tc.want)
		}
	}
}

func TestTrustedProxies_NarrowsDefault(t *testing.T) {
	e := newRealIPEcho(&config.Config{TrustedProxies: "203.0.113.0/24"})
	if got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7"); got != "172.18.0.5" {
		t.Errorf("RealIP = %q, want the private peer 172.18.0.5 once TRUSTED_PROXIES is set", got)
	}
}

func TestTrustedProxies_BlankKeepsDefault(t *testing.T) {
	for _, v := range []string{"", "  ", " , "} {
		e := newRealIPEcho(&config.Config{TrustedProxies: v})
		if got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7"); got != "198.51.100.7" {
			t.Errorf("TRUSTED_PROXIES=%q: RealIP = %q, want 198.51.100.7", v, got)
		}
	}
}

func TestTrustedProxies_HostBitsMasked(t *testing.T) {
	e := newRealIPEcho(&config.Config{TrustedProxies: "10.1.2.3/8"})
	if got := realIPFor(t, e, "10.200.0.1:1000", "198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("RealIP = %q, want 198.51.100.7 (10.1.2.3/8 masks to 10.0.0.0/8)", got)
	}
}

// A value that fails to parse must never widen trust: headers are ignored.
func TestTrustedProxies_BadValueFallsBackToPeer(t *testing.T) {
	e := newRealIPEcho(&config.Config{TrustedProxies: "10.0.0.0/33"})
	if got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7"); got != "172.18.0.5" {
		t.Errorf("RealIP = %q, want the peer 172.18.0.5", got)
	}
}

func TestParseTrustedProxies_Invalid(t *testing.T) {
	for _, entry := range []string{"10.0.0.0/33", "10.0.0.1", "proxy.local"} {
		_, err := config.ParseTrustedProxies("192.168.0.0/16, " + entry)
		if err == nil {
			t.Errorf("entry %q: expected an error", entry)
			continue
		}
		if !strings.Contains(err.Error(), entry) {
			t.Errorf("entry %q: error %q does not name the entry", entry, err)
		}
	}
}

func TestParseTrustedProxies_EmptyEntries(t *testing.T) {
	for _, in := range []string{"", "   ", " , ", ",,"} {
		got, err := config.ParseTrustedProxies(in)
		if err != nil || len(got) != 0 {
			t.Errorf("ParseTrustedProxies(%q) = %v, %v; want no prefixes and no error", in, got, err)
		}
	}
}

func TestParseTrustedProxies_MasksHostBits(t *testing.T) {
	got, err := config.ParseTrustedProxies("10.1.2.3/8")
	if err != nil || len(got) != 1 || got[0].String() != "10.0.0.0/8" {
		t.Errorf("ParseTrustedProxies = %v, %v; want [10.0.0.0/8]", got, err)
	}
}

func TestValidateServe_RejectsBadTrustedProxies(t *testing.T) {
	cfg := &config.Config{
		SecretKey:         strings.Repeat("k", 32),
		LocalAuthEnabled:  true,
		LocalAuthEmail:    "admin@example.com",
		LocalAuthPassword: "correct horse battery staple",
		TrustedProxies:    "10.0.0.0/33",
	}
	err := cfg.ValidateServe()
	if err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Fatalf("ValidateServe error = %v, want one mentioning TRUSTED_PROXIES", err)
	}
	cfg.TrustedProxies = "10.0.0.0/8"
	if err := cfg.ValidateServe(); err != nil {
		t.Errorf("ValidateServe with a valid TRUSTED_PROXIES = %v, want nil", err)
	}
}

func TestRealIP_IPv6ULAProxy(t *testing.T) {
	e := newRealIPEcho(&config.Config{})
	if got := realIPFor(t, e, "[fd00::5]:443", "2001:db8::7"); got != "2001:db8::7" {
		t.Errorf("RealIP = %q, want 2001:db8::7", got)
	}
}

// newRunnerRealIPEcho wires the full extractor with the given runner ranges
// loaded, as Server.Start does after reading runner_networks.
func newRunnerRealIPEcho(cfg *config.Config, cidrs, gateways []string) *echo.Echo {
	x := newRealIP(cfg)
	x.set(newRunnerRanges(cidrs, gateways))
	e := echo.New()
	e.IPExtractor = x.extract
	e.GET("/ip", func(c echo.Context) error {
		return c.String(http.StatusOK, c.RealIP())
	})
	return e
}

var (
	testRunnerCIDRs    = []string{"172.20.0.0/16"}
	testRunnerGateways = []string{"172.20.0.1"}
)

func TestRealIP_RunnerPeerHeaderIgnored(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, testRunnerCIDRs, testRunnerGateways)
	got := realIPFor(t, e, "172.20.0.7:40000", "198.51.100.99")
	if got != "172.20.0.7" {
		t.Errorf("RealIP = %q, want the run container 172.20.0.7", got)
	}
}

func TestRealIP_RunnerPeerRealIPHeaderIgnored(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, testRunnerCIDRs, testRunnerGateways)
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "172.20.0.7:40000"
	req.Header.Set(echo.HeaderXRealIP, "198.51.100.99")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "172.20.0.7" {
		t.Errorf("RealIP = %q, want 172.20.0.7 (X-Real-IP must be ignored)", got)
	}
}

func TestRealIP_RunnerPeerIPv4Mapped(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, testRunnerCIDRs, testRunnerGateways)
	got := realIPFor(t, e, "[::ffff:172.20.0.7]:40000", "198.51.100.99")
	if got != "172.20.0.7" {
		t.Errorf("RealIP = %q, want 172.20.0.7", got)
	}
}

func TestRealIP_RunnerGatewayKeepsProxyTrust(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, testRunnerCIDRs, testRunnerGateways)
	got := realIPFor(t, e, "172.20.0.1:40000", "198.51.100.5")
	if got != "198.51.100.5" {
		t.Errorf("RealIP = %q, want 198.51.100.5 (gateway is the host-published port path)", got)
	}
}

func TestRealIP_CaddyStillForwardsWithRunnerRanges(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, testRunnerCIDRs, testRunnerGateways)
	got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7")
	if got != "198.51.100.7" {
		t.Errorf("RealIP = %q, want 198.51.100.7", got)
	}
}

// The runner exclusion must win even when the operator's TRUSTED_PROXIES range
// covers the runner subnet.
func TestRealIP_RunnerExclusionBeatsTrustedProxies(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{TrustedProxies: "172.16.0.0/12"}, testRunnerCIDRs, testRunnerGateways)
	if got := realIPFor(t, e, "172.20.0.7:40000", "198.51.100.99"); got != "172.20.0.7" {
		t.Errorf("RealIP = %q, want 172.20.0.7", got)
	}
	// A non-runner peer in the same trusted range still forwards.
	if got := realIPFor(t, e, "172.18.0.5:41000", "198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("RealIP = %q, want 198.51.100.7", got)
	}
}

func TestRealIP_RunnerIPv6Subnet(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, []string{"fd00:20::/64"}, []string{"fd00:20::1"})
	if got := realIPFor(t, e, "[fd00:20::7]:40000", "2001:db8::7"); got != "fd00:20::7" {
		t.Errorf("RealIP = %q, want fd00:20::7", got)
	}
}

func TestRealIP_NoRunnerRangesBehavesAsBefore(t *testing.T) {
	e := newRunnerRealIPEcho(&config.Config{}, nil, nil)
	if got := realIPFor(t, e, "172.20.0.7:40000", "198.51.100.99"); got != "198.51.100.99" {
		t.Errorf("RealIP = %q, want 198.51.100.99 with no ranges loaded", got)
	}
}

// TestRateLimit_RunnerCannotRotateForgedHeaders is the D-10 required test: run
// code that sends a different X-Forwarded-For on every request still lands in
// one bucket and is rejected on the 6th request of the burst-5 limiter.
func TestRateLimit_RunnerCannotRotateForgedHeaders(t *testing.T) {
	x := newRealIP(&config.Config{})
	x.set(newRunnerRanges(testRunnerCIDRs, testRunnerGateways))
	e := echo.New()
	e.IPExtractor = x.extract
	e.POST("/auth/local", func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	}, newRateLimiter(10.0/60, 5))

	for i := 1; i <= 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/auth/local", nil)
		req.RemoteAddr = "172.20.0.7:40000"
		req.Header.Set(echo.HeaderXForwardedFor, "198.51.100."+strconv.Itoa(i))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		want := http.StatusOK
		if i == 6 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("request %d = %d, want %d", i, rec.Code, want)
		}
	}
}

func TestRealIP_LoadsRecordedRanges(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	const name = "crucible-runner-realip-test"
	_, err := pool.Exec(ctx, `
		INSERT INTO runner_networks (name, cidrs, gateways)
		VALUES ($1, '{172.29.0.0/16,fd00:29::/64}', '{172.29.0.1,not-an-ip}')
		ON CONFLICT (name) DO UPDATE SET cidrs = EXCLUDED.cidrs, gateways = EXCLUDED.gateways
	`, name)
	if err != nil {
		t.Fatalf("insert runner_networks: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM runner_networks WHERE name = $1`, name)
	})

	x := newRealIP(&config.Config{})
	x.load(ctx, pool)
	e := echo.New()
	e.IPExtractor = x.extract
	e.GET("/ip", func(c echo.Context) error { return c.String(http.StatusOK, c.RealIP()) })

	if got := realIPFor(t, e, "172.29.0.7:40000", "198.51.100.99"); got != "172.29.0.7" {
		t.Errorf("RealIP = %q, want the run container 172.29.0.7", got)
	}
	if got := realIPFor(t, e, "172.29.0.1:40000", "198.51.100.5"); got != "198.51.100.5" {
		t.Errorf("RealIP = %q, want 198.51.100.5 from the gateway", got)
	}

	// A failed refresh keeps the last good set.
	broken, cancel := context.WithCancel(ctx)
	cancel()
	x.load(broken, pool)
	if got := realIPFor(t, e, "172.29.0.7:40000", "198.51.100.99"); got != "172.29.0.7" {
		t.Errorf("after failed refresh RealIP = %q, want 172.29.0.7", got)
	}
}
