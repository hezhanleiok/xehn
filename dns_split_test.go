package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// geoHome gives the test a core directory that passes geoDataReady, because the
// DNS split is only rendered when the geosite categories the policy keys on are
// actually loadable.
func geoHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("WARP_CLIENT_HOME", home)
	dir := filepath.Join(home, "core")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 1024*1024)
	for _, n := range []string{"geosite.dat", "geoip.metadb"} {
		if err := os.WriteFile(filepath.Join(dir, n), blob, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The bugs this pins down, both measured:
//
//  1. bypass mode resolved baidu.com through 8.8.8.8 over plain UDP, which a
//     mainland link blackholes or answers from the local ISP — a stall per
//     lookup for direct traffic.
//  2. the fix for (1) then made the DOMESTIC resolver the default, which leaked:
//     nameserver-policy only splits geosite:cn and geosite:geolocation-!cn, so
//     a name in neither category (measured: whoami.ds.akahelp.net) fell through
//     to 223.5.5.5 DIRECT. Akamai's authoritative answer reported
//     ecs 171.11.145.0/24 — the home line — while the session exit was WARP.
//
// The correct shape is therefore: default = the pinned foreign DoH (so an
// uncategorised name leaves through the exit), mainland = the policy, and a
// mainland name's answer still comes from a domestic resolver.
func TestBypassDNSResolvesDomesticLocally(t *testing.T) {
	geoHome(t)
	// dns is empty on purpose: that is the shipped default (8.8.8.8/1.1.1.1).
	// A custom list is the user's own choice and is covered by the render test.
	o := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN-test", proxyMode: modeBypass, psiphonMode: true,
		dnsLeak: true,
	}
	var b strings.Builder
	writeDNSAndTun(&b, o, dnsEgressGroup(o))
	out := b.String()

	// The default must never be a plaintext resolver: plaintext is answered by
	// whichever resolver has the lowest RTT (always the domestic one), and the
	// query itself leaves from this machine.
	if !strings.Contains(out, "https://8.8.8.8/dns-query#PSIPHON") {
		t.Fatalf("default nameserver is not the pinned DoH, so uncategorised names leak:\n%s", out)
	}
	if strings.Contains(out, "  nameserver:\n    - 223.5.5.5") {
		t.Fatalf("domestic plaintext resolver is the default, which leaks every uncategorised name:\n%s", out)
	}
	if !strings.Contains(out, `"geosite:cn": 223.5.5.5`) {
		t.Fatalf("missing the mainland policy:\n%s", out)
	}
	// Pinned to the exit group: without the tag mihomo dials the DoH endpoint
	// from this machine, which is the leak.
	if !strings.Contains(out, `"geosite:geolocation-!cn": "https://8.8.8.8/dns-query#PSIPHON"`) {
		t.Fatalf("foreign lookups are not pinned to the exit:\n%s", out)
	}
	if !strings.Contains(out, "  proxy-server-nameserver:\n    - 223.5.5.5\n") {
		t.Fatalf("proxy server names should resolve domestically:\n%s", out)
	}
}


func TestGlobalDNSKeepsConfiguredResolvers(t *testing.T) {
	geoHome(t)
	o := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN-test", proxyMode: modeGlobal,
		dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
	}
	var b strings.Builder
	writeDNSAndTun(&b, o, dnsEgressGroup(o))
	out := b.String()

	if !strings.Contains(out, "  nameserver:\n    - 8.8.8.8\n") {
		t.Fatalf("global mode should keep the configured resolver:\n%s", out)
	}
	if strings.Contains(out, "nameserver-policy") {
		t.Fatalf("global mode should not split resolution:\n%s", out)
	}
}

// The leak this pins down was measured, not theorised. In the 1.1.45 log with a
// Psiphon exit, every `8.8.8.8:53` line reads
//
//	[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using DIRECT
//
// while the same session's DoH over TCP is correctly "using PSIPHON". The
// mechanism is in mihomo's tunnel matcher:
//
//	if metadata.NetWork == C.UDP && !adapter.SupportUDP() { continue }
//
// `continue` advances to the next rule, so a resolver pinned to a TCP-only exit
// skips every remaining rule and matches fall through to DIRECT — the query
// leaves the machine from the ISP's resolver.
func TestPlaintextResolverNeverLeaksThroughUDP(t *testing.T) {
	geoHome(t)
	for _, preset := range []string{modeGlobal, modeCustom, modeBlacklist} {
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
			tunDevice: "XEHN-test", proxyMode: preset, psiphonMode: true,
			dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
		}
		var b strings.Builder
		writeDNSAndTun(&b, o, dnsEgressGroup(o))
		out := b.String()

		// The default resolver must be the exit-pinned DoH, which rides TCP.
		if !strings.Contains(out, "  nameserver:\n    - https://8.8.8.8/dns-query#PSIPHON\n") {
			t.Errorf("%s: a plaintext resolver survives behind a UDP-less exit:\n%s", preset, out)
		}
		// And the same list must not be asked for the DoH host either, since
		// that lookup would hit the identical dead end.
		for _, plain := range []string{"\n    - 8.8.8.8\n", "\n    - 1.1.1.1\n"} {
			if strings.Contains(out, plain) {
				t.Errorf("%s: plaintext resolver %q still present:\n%s",
					preset, strings.TrimSpace(plain), out)
			}
		}
	}
}

// A TCP-capable exit must keep its plaintext resolvers: OpenVPN and WARP both
// declare `udp: true`, so their DNS works, and switching them to DoH would cost
// a round-trip per lookup for no benefit.
func TestUDPCapableExitKeepsPlaintextResolvers(t *testing.T) {
	geoHome(t)
	for _, preset := range []string{modeGlobal, modeCustom} {
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
			tunDevice: "XEHN-test", proxyMode: preset, openvpnMode: true,
			dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
		}
		var b strings.Builder
		writeDNSAndTun(&b, o, dnsEgressGroup(o))
		out := b.String()
		if !strings.Contains(out, "  nameserver:\n    - 8.8.8.8\n") {
			t.Errorf("%s: OpenVPN exit lost its plaintext resolvers:\n%s", preset, out)
		}
	}
}

func TestForeignDoHShape(t *testing.T) {
	cases := []struct {
		dns    string
		egress string
		want   string
	}{
		{"8.8.8.8", "PSIPHON", "https://8.8.8.8/dns-query#PSIPHON"},
		{"", "PSIPHON", "https://8.8.8.8/dns-query#PSIPHON"},
		{"https://dns.google/dns-query", "SUB-EXIT", "https://dns.google/dns-query#SUB-EXIT"},
		{"tls://1.1.1.1", "OPENVPN", "tls://1.1.1.1#OPENVPN"},
		{"1.1.1.1", "", "https://1.1.1.1/dns-query"},
	}
	for _, c := range cases {
		got := foreignDoH(options{dns: c.dns}, c.egress)
		if got != c.want {
			t.Errorf("foreignDoH(%q, %q) = %q, want %q", c.dns, c.egress, got, c.want)
		}
	}
}

func TestDNSEgressGroupPerMode(t *testing.T) {
	if g := dnsEgressGroup(options{psiphonMode: true}); g != mihomoExitGroup {
		t.Errorf("psiphon = %q, want %q", g, mihomoExitGroup)
	}
	if g := dnsEgressGroup(options{openvpnMode: true}); g != mihomoOpenVPNGroup {
		t.Errorf("openvpn = %q, want %q", g, mihomoOpenVPNGroup)
	}
	if g := dnsEgressGroup(options{connMode: "subscription"}); g != subExitGroup {
		t.Errorf("subscription = %q, want %q", g, subExitGroup)
	}
	if g := dnsEgressGroup(options{}); g != mihomoBaseGroup {
		t.Errorf("plain warp = %q, want %q", g, mihomoBaseGroup)
	}
}

// The leak this pins down was measured in subscription mode in 1.1.45, not
// theorised. The rendered config carried
//
//	proxy-server-nameserver:
//	  - 8.8.8.8
//	  - 1.1.1.1
//
// because subscription mode rewrites the resolver list to foreign-only
// (renderSubscriptionConfig sets dns = "8.8.8.8, 1.1.1.1" precisely so a
// domestic resolver cannot answer a CDN front). proxy-server-nameserver is
// parsed with respectRules OFF, so those entries became plaintext UDP 53 dials
// straight from the host: core.log showed three `8.8.8.8:53 using DIRECT` and
// three `1.1.1.1:53 using DIRECT` in one session, i.e. the exit IP was hidden
// but the queries still left with the ISP's source address.
//
// The fix is unconditional: whatever path picked the list, a list without a
// mainland resolver is replaced by the domestic pair.
func TestProxyServerResolverNeverForeign(t *testing.T) {
	geoHome(t)
	for _, c := range []struct {
		name   string
		opts   options
		egress string
	}{
		{
			name: "subscription foreign-only list",
			opts: options{
				mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
				tunDevice: "XEHN-test", proxyMode: modeBypass, dnsLeak: true,
				dns: "8.8.8.8, 1.1.1.1", connMode: "subscription",
			},
			egress: subExitGroup,
		},
		{
			name: "custom preset foreign-only list",
			opts: options{
				mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
				tunDevice: "XEHN-test", proxyMode: modeCustom, dnsLeak: true,
				dns: "8.8.8.8, 1.1.1.1",
			},
			egress: mihomoBaseGroup,
		},
		{
			name: "global preset DoH list",
			opts: options{
				mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
				tunDevice: "XEHN-test", proxyMode: modeGlobal, dnsLeak: true,
				dns: "https://1.1.1.1/dns-query",
			},
			egress: mihomoBaseGroup,
		},
	} {
		var b strings.Builder
		writeDNSAndTun(&b, c.opts, c.egress)
		out := b.String()

		marker := "proxy-server-nameserver:"
		i := strings.Index(out, marker)
		if i < 0 {
			t.Fatalf("%s: no proxy-server-nameserver block:/n%s", c.name, out)
		}
		block := out[i:]
		if j := strings.Index(block, "\n  nameserver:"); j > 0 {
			block = block[:j]
		}
		for _, foreign := range []string{"8.8.8.8", "1.1.1.1", "1.0.0.1"} {
			if strings.Contains(block, foreign) {
				t.Errorf("%s: proxy-server-nameserver dials %s directly, which leaks:/n%s",
					c.name, foreign, block)
			}
		}
		if !strings.Contains(block, "223.5.5.5") {
			t.Errorf("%s: proxy-server-nameserver has no mainland resolver:/n%s", c.name, block)
		}
	}
}
