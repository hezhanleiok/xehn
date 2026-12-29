package main

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

// A v4-only TUN leaves the physical adapter holding the only IPv6 default
// route: mihomo installs a default route for a family only when the TUN has an
// address in it. On a China Telecom line that meant ::/0 stayed on WLAN via the
// router's fe80::5, and every AAAA lookup plus every IPv6 connection left the
// machine outside the tunnel — the leak reported as "TUN on, WARP and
// subscription both leak DNS".
func TestTUNConfigCarriesBothAddressFamilies(t *testing.T) {
	opts := options{
		tunMode:   true,
		tunDevice: "XEHN",
		connMode:  "subscription",
		proxyMode: modeCustom,
		dnsLeak:   true,
		mixedPort: 7890,
		apiPort:   9090,
		customProxies: []ProxySpec{
			{Name: "node-a", Type: "ss", Fields: map[string]any{
				"server": "1.2.3.4", "port": 8388, "cipher": "aes-128-gcm", "password": "pw",
			}},
		},
		activeProxy: "node-a",
	}
	b, err := renderSubscriptionConfig(opts)
	if err != nil {
		t.Fatalf("renderSubscriptionConfig: %v", err)
	}
	cfg := string(b)
	for _, want := range []string{
		"inet4-address: [" + tunPrefixIPv4 + "]",
		"inet6-address: [" + tunPrefixIPv6 + "]",
		"dns-hijack:\n    - any:53",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("TUN config missing %q\n%s", want, cfg)
		}
	}
}

// The guard lives in another package and pins the same prefix as its own
// constant. If the two drift, the host is pointed at an address the TUN does
// not route and DNS dies on connect — which reads to a user as "the client
// broke my internet", not as a bug.
func TestGuardIPv6GatewayMatchesTheTUNPrefix(t *testing.T) {
	prefix, err := netip.ParsePrefix(tunPrefixIPv6)
	if err != nil {
		t.Fatalf("tunPrefixIPv6 %q does not parse: %v", tunPrefixIPv6, err)
	}
	resolvers := core.DNSGuardResolversV6()
	if len(resolvers) == 0 {
		t.Fatal("no IPv6 guard resolvers")
	}
	for _, s := range resolvers {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("%q does not parse: %v", s, err)
		}
		if !prefix.Contains(addr) {
			t.Errorf("guard resolver %s is outside the TUN prefix %s", addr, prefix)
		}
		if addr == prefix.Addr() {
			t.Errorf("guard resolver %s is the TUN's own address", addr)
		}
	}
}

// System-proxy sessions must not grow a TUN section — the address lines are
// rendered inside the same block for that reason.
func TestSystemProxyConfigHasNoTUNAddresses(t *testing.T) {
	opts := options{
		tunMode:   false,
		connMode:  "subscription",
		proxyMode: modeCustom,
		dnsLeak:   true,
		mixedPort: 7890,
		apiPort:   9090,
		customProxies: []ProxySpec{
			{Name: "node-a", Type: "ss", Fields: map[string]any{
				"server": "1.2.3.4", "port": 8388, "cipher": "aes-128-gcm", "password": "pw",
			}},
		},
		activeProxy: "node-a",
	}
	b, err := renderSubscriptionConfig(opts)
	if err != nil {
		t.Fatalf("renderSubscriptionConfig: %v", err)
	}
	if cfg := string(b); strings.Contains(cfg, "inet6-address") || strings.Contains(cfg, "inet4-address") {
		t.Errorf("system-proxy config carries TUN addresses\n%s", cfg)
	}
}
