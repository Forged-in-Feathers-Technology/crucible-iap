// SPDX-License-Identifier: AGPL-3.0-or-later

package runner

import (
	"context"
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/network"

	"github.com/ponack/crucible-iap/internal/testutil"
)

func ipam(cfgs ...network.IPAMConfig) network.IPAM { return network.IPAM{Config: cfgs} }

func assertRanges(t *testing.T, gotC, gotG, wantC, wantG []string) {
	t.Helper()
	if !reflect.DeepEqual(gotC, wantC) || !reflect.DeepEqual(gotG, wantG) {
		t.Errorf("networkRanges = %v / %v, want %v / %v", gotC, gotG, wantC, wantG)
	}
}

func TestNetworkRanges_ExplicitGateway(t *testing.T) {
	c, g := networkRanges(ipam(network.IPAMConfig{Subnet: "172.20.0.0/16", Gateway: "172.20.0.1"}))
	assertRanges(t, c, g, []string{"172.20.0.0/16"}, []string{"172.20.0.1"})
}

func TestNetworkRanges_DefaultGateway(t *testing.T) {
	c, g := networkRanges(ipam(network.IPAMConfig{Subnet: "172.20.0.0/16"}))
	assertRanges(t, c, g, []string{"172.20.0.0/16"}, []string{"172.20.0.1"})
}

func TestNetworkRanges_IPv6(t *testing.T) {
	c, g := networkRanges(ipam(network.IPAMConfig{Subnet: "fd00:20::/64"}))
	assertRanges(t, c, g, []string{"fd00:20::/64"}, []string{"fd00:20::1"})
}

func TestNetworkRanges_SkipsUnparsable(t *testing.T) {
	c, g := networkRanges(ipam(
		network.IPAMConfig{Subnet: "not-a-subnet", Gateway: "10.0.0.1"},
		network.IPAMConfig{Subnet: ""},
		network.IPAMConfig{Subnet: "10.9.0.0/24", Gateway: "garbage"},
	))
	assertRanges(t, c, g, []string{"10.9.0.0/24"}, []string{"10.9.0.1"})
}

func TestNetworkRanges_MasksHostBits(t *testing.T) {
	c, g := networkRanges(ipam(network.IPAMConfig{Subnet: "172.20.5.9/16"}))
	assertRanges(t, c, g, []string{"172.20.0.0/16"}, []string{"172.20.0.1"})
}

func TestRecordNetworkRanges_Upsert(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	const name = "crucible-runner-upsert-test"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM runner_networks WHERE name = $1`, name)
	})

	if err := recordNetworkRanges(ctx, pool, name, []string{"172.20.0.0/16"}, []string{"172.20.0.1"}); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := recordNetworkRanges(ctx, pool, name, []string{"10.7.0.0/24", "fd00::/64"}, []string{"10.7.0.1", "fd00::1"}); err != nil {
		t.Fatalf("second record: %v", err)
	}

	var n int
	var cidrs, gateways []string
	err := pool.QueryRow(ctx, `SELECT count(*) FROM runner_networks WHERE name = $1`, name).Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("rows for %q = %d (err %v), want 1", name, n, err)
	}
	err = pool.QueryRow(ctx, `SELECT cidrs, gateways FROM runner_networks WHERE name = $1`, name).Scan(&cidrs, &gateways)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	assertRanges(t, cidrs, gateways, []string{"10.7.0.0/24", "fd00::/64"}, []string{"10.7.0.1", "fd00::1"})
}
