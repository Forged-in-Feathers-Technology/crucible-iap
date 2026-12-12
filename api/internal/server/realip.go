// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"log/slog"
	"net"
	"net/netip"

	"github.com/labstack/echo/v4"

	"github.com/ponack/crucible-iap/internal/config"
)

// newRealIPExtractor returns the extractor behind c.RealIP().
//
// Since v4.16.3 echo returns the TCP peer address from c.RealIP() unless
// Echo.IPExtractor is set. The bundled Caddy reaches the API from a private
// Docker network, so without an extractor every audit IPAddress and every
// RealIP-keyed rate limiter would see the proxy instead of the client.
//
// ExtractIPFromXFFHeader honours X-Forwarded-For only when the TCP peer is
// trusted, walks the header right to left and returns the first untrusted hop,
// so a client-supplied prefix cannot choose its own address.
//
// With TRUSTED_PROXIES unset the trusted peers are loopback, link-local and
// private ranges (RFC1918 and fc00::/7). With TRUSTED_PROXIES set, only the
// listed ranges are trusted. A value that fails to parse falls back to the TCP
// peer address so forwarding headers are never trusted by mistake.
//
// The result governs the audit IPAddress field and every limiter that keys on
// c.RealIP().
func newRealIPExtractor(cfg *config.Config) echo.IPExtractor {
	prefixes, err := config.ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		slog.Error("server: invalid TRUSTED_PROXIES, ignoring forwarding headers", "err", err)
		return echo.ExtractIPDirect()
	}
	if len(prefixes) == 0 {
		slog.Info("server: client IP trust", "mode", "default", "ranges", "loopback, link-local, private")
		return echo.ExtractIPFromXFFHeader()
	}

	opts := []echo.TrustOption{
		echo.TrustLoopback(false),
		echo.TrustLinkLocal(false),
		echo.TrustPrivateNet(false),
	}
	ranges := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		opts = append(opts, echo.TrustIPRange(prefixToIPNet(p)))
		ranges = append(ranges, p.String())
	}
	slog.Info("server: client IP trust", "mode", "explicit", "ranges", ranges)
	return echo.ExtractIPFromXFFHeader(opts...)
}

// prefixToIPNet converts a masked netip.Prefix to the *net.IPNet echo expects.
func prefixToIPNet(p netip.Prefix) *net.IPNet {
	addr := p.Addr().AsSlice()
	return &net.IPNet{IP: net.IP(addr), Mask: net.CIDRMask(p.Bits(), len(addr)*8)}
}
