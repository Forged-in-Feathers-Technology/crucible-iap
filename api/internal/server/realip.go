// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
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
// so a client-supplied prefix cannot choose its own address. The default trust
// is loopback, link-local and private ranges (RFC1918 and fc00::/7).
//
// The result governs the audit IPAddress field and every limiter that keys on
// c.RealIP().
func newRealIPExtractor(cfg *config.Config) echo.IPExtractor {
	_ = cfg // consumed once TRUSTED_PROXIES is added
	return echo.ExtractIPFromXFFHeader()
}
