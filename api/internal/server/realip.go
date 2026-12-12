// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"

	"github.com/ponack/crucible-iap/internal/config"
)

// runnerRanges is the set of run-container subnets loaded from runner_networks.
type runnerRanges struct {
	prefixes []netip.Prefix
	gateways map[netip.Addr]struct{}
}

// newRunnerRanges parses recorded CIDRs and gateway addresses. Invalid entries
// are logged and skipped.
func newRunnerRanges(cidrs, gateways []string) *runnerRanges {
	r := &runnerRanges{gateways: make(map[netip.Addr]struct{}, len(gateways))}
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			slog.Warn("server: ignoring invalid runner network cidr", "cidr", c, "err", err)
			continue
		}
		r.prefixes = append(r.prefixes, p.Masked())
	}
	for _, g := range gateways {
		a, err := netip.ParseAddr(g)
		if err != nil {
			slog.Warn("server: ignoring invalid runner network gateway", "gateway", g, "err", err)
			continue
		}
		r.gateways[a.Unmap()] = struct{}{}
	}
	return r
}

// contains reports whether addr is a run container: inside a recorded runner
// subnet and not that subnet's gateway.
func (r *runnerRanges) contains(addr netip.Addr) bool {
	if _, ok := r.gateways[addr]; ok {
		return false
	}
	for _, p := range r.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// realIPExtractor resolves the client address for c.RealIP(). Peers that are
// run containers are attributed to their own address; everyone else goes
// through the TRUSTED_PROXIES-aware X-Forwarded-For extractor.
type realIPExtractor struct {
	base   echo.IPExtractor
	ranges atomic.Pointer[runnerRanges]
}

// newRealIPExtractor returns the extractor behind c.RealIP() without the
// run-container exclusion; Server uses newRealIP so it can load the ranges.
func newRealIPExtractor(cfg *config.Config) echo.IPExtractor {
	return newRealIP(cfg).extract
}

// newRealIP builds the full extractor. Runner ranges are empty until load or
// set is called.
func newRealIP(cfg *config.Config) *realIPExtractor {
	x := &realIPExtractor{base: newBaseExtractor(cfg)}
	x.set(newRunnerRanges(nil, nil))
	return x
}

func (x *realIPExtractor) set(r *runnerRanges) { x.ranges.Store(r) }

// extract implements echo.IPExtractor. Run containers run tenant code, so
// whatever forwarding headers they send are ignored whatever TRUSTED_PROXIES
// says: the audit IPAddress and the rate-limit bucket are the container's own
// address.
func (x *realIPExtractor) extract(req *http.Request) string {
	if peer, ok := peerAddr(req); ok && x.ranges.Load().contains(peer) {
		return peer.String()
	}
	return x.base(req)
}

// peerAddr returns the TCP peer of req with any IPv6 zone removed and an
// IPv4-mapped IPv6 address unmapped.
func peerAddr(req *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().WithZone("").Unmap(), true
}

// load replaces the runner ranges with the contents of runner_networks. On a
// query error the previous set is kept.
func (x *realIPExtractor) load(ctx context.Context, pool *pgxpool.Pool) {
	rows, err := pool.Query(ctx, `SELECT cidrs, gateways FROM runner_networks`)
	if err != nil {
		slog.Warn("server: load runner network ranges", "err", err)
		return
	}
	defer rows.Close()
	var cidrs, gateways []string
	for rows.Next() {
		var c, g []string
		if err := rows.Scan(&c, &g); err != nil {
			slog.Warn("server: load runner network ranges", "err", err)
			return
		}
		cidrs = append(cidrs, c...)
		gateways = append(gateways, g...)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("server: load runner network ranges", "err", err)
		return
	}
	x.set(newRunnerRanges(cidrs, gateways))
}

// run reloads the runner ranges every interval until ctx is done, so a worker
// that re-records a changed network is picked up without restarting the API.
func (x *realIPExtractor) run(ctx context.Context, pool *pgxpool.Pool, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			x.load(ctx, pool)
		}
	}
}

// newBaseExtractor returns the proxy-trust extractor used for every peer that
// is not a run container.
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
func newBaseExtractor(cfg *config.Config) echo.IPExtractor {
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
