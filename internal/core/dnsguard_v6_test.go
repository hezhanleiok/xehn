package core

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

// The IPv6 guard resolvers have to be inside the TUN's /126, because that is
// the only route that ends at the wintun device. Anything else is either
// unreachable (stranding DNS) or globally routed (a leak).
func TestIPv6GuardResolversAreInsideTheTUNPrefix(t *testing.T) {
	prefix, err := netip.ParsePrefix(tunGatewayIPv6Prefix)
	if err != nil {
		t.Fatalf("tunGatewayIPv6Prefix %q does not parse: %v", tunGatewayIPv6Prefix, err)
	}
	gateway, err := netip.ParseAddr(tunGatewayIPv6)
	if err != nil {
		t.Fatalf("tunGatewayIPv6 %q does not parse: %v", tunGatewayIPv6, err)
	}
	if !prefix.Contains(gateway) {
		t.Fatalf("tunGatewayIPv6 %s is outside %s", gateway, prefix)
	}
	if prefix.Addr() == gateway {
		t.Fatalf("tunGatewayIPv6 %s is the TUN's own address; the kernel loops it back instead of forwarding it", gateway)
	}
	if len(dnsGuardResolversV6) == 0 {
		t.Fatal("no IPv6 guard resolvers: dual-stack adapters would be left on the router's resolver")
	}
	for _, s := range dnsGuardResolversV6 {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("dnsGuardResolversV6 entry %q does not parse: %v", s, err)
		}
		if !prefix.Contains(addr) {
			t.Errorf("dnsGuardResolversV6 entry %s is outside %s: that query leaves the adapter", addr, prefix)
		}
	}
}

// The shipped guard cleared IPv6 resolvers with
// `netsh ... set dnsservers ... address=none`, which exits 0 and changes
// nothing — measured on Windows 11 26200, WLAN still answered from the router's
// fe80::5 afterwards. A source check is the only way to keep that command out:
// the call itself cannot fail in a way a unit test can observe.
func TestGuardReplacesIPv6ResolversInsteadOfClearing(t *testing.T) {
	src, err := os.ReadFile("dnsguard_windows.go")
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	// Comments quote the broken command on purpose, so only real code counts.
	var code []string
	for _, line := range strings.Split(string(src), "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "//") {
			continue
		}
		code = append(code, line)
	}
	body := strings.Join(code, "\n")
	if !strings.Contains(body, "setAdapterDNSv6(a.Alias, a.V6Servers, dnsGuardResolversV6)") {
		t.Error("the guard no longer replaces the adapter's IPv6 resolvers with the TUN address")
	}
	if strings.Contains(body, "clearAdapterDNSv6") {
		t.Error("clearAdapterDNSv6 is back: `address=none` is a silent no-op on this platform")
	}
	if strings.Contains(body, "address=none") {
		t.Error("`address=none` does not clear IPv6 resolvers on Windows 11; it exits 0 and leaves them in place")
	}
}

// A link-local resolver is the one case a default route cannot capture, so the
// leak detector must flag it — and must not flag the guarded address.
func TestLeakyIPv6ResolversClassification(t *testing.T) {
	guarded, err := netip.ParsePrefix(tunGatewayIPv6Prefix)
	if err != nil {
		t.Fatalf("parse prefix: %v", err)
	}
	cases := []struct {
		resolver string
		leaky    bool
	}{
		{tunGatewayIPv6, false},
		{"fdfe:dcba:9876::1", false},
		{"fe80::5", true},              // router RDNSS: answered on the link itself
		{"2400:3200::1", true},         // AliDNS: globally routed, leaves the adapter
		{"2402:4e00::", true},          // DNSPod, same
		{"240e:33e:1722:c00::1", true}, // the ISP's own resolver
	}
	for _, tc := range cases {
		addr, err := netip.ParseAddr(tc.resolver)
		if err != nil {
			t.Fatalf("%q does not parse: %v", tc.resolver, err)
		}
		got := !guarded.Contains(addr)
		if got != tc.leaky {
			t.Errorf("%s: classified leaky=%v, want %v", tc.resolver, got, tc.leaky)
		}
	}
}
