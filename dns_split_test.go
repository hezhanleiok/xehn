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
	// The mainland half must be ENCRYPTED. A plaintext entry here leaves as
	// UDP/53, which mainland ISPs intercept regardless of destination, and a
	// leak test then reports the ISP's own resolver (measured on the user's
	// line: 123.161.62.177 and 36.99.143.37, both Henan Telecom, against a
	// Japan exit).
	if !strings.Contains(out, `"geosite:cn": https://223.6.6.6/dns-query`) {
		t.Fatalf("mainland policy is not encrypted DoH, so the ISP can intercept it:\n%s", out)
	}
	// Pinned to the exit group: without the tag mihomo dials the DoH endpoint
	// from this machine, which is the leak.
	if !strings.Contains(out, `"geosite:geolocation-!cn": "https://8.8.8.8/dns-query#PSIPHON"`) {
		t.Fatalf("foreign lookups are not pinned to the exit:\n%s", out)
	}
	if i := strings.Index(out, "proxy-server-nameserver:"); i < 0 ||
		!strings.Contains(out[i:], "https://223.6.6.6/dns-query") {
		t.Fatalf("proxy server names should resolve through the encrypted domestic resolver:\n%s", out)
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

// A genuinely UDP-capable exit keeps its plaintext resolvers: WARP carries
// datagrams, so its DNS works, and switching it to DoH would cost a round-trip
// per lookup for no benefit.
//
// OpenVPN used to be in this list on the strength of its outbound declaring
// `udp: true`. That declaration is a lie — third_party/mihomo/openvpn is
// TCP-only — and believing it is what leaked: ipspot reported China Telecom
// resolvers behind a Japanese exit. OpenVPN now asserts the opposite in
// TestWARPOpenVPNDNSIsDoH / TestSubscriptionOpenVPNDNSIsDoH.
func TestUDPCapableExitKeepsPlaintextResolvers(t *testing.T) {
	geoHome(t)
	for _, preset := range []string{modeGlobal, modeCustom} {
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
			tunDevice: "XEHN-test", proxyMode: preset,
			dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
		}
		var b strings.Builder
		writeDNSAndTun(&b, o, dnsEgressGroup(o))
		out := b.String()
		if !strings.Contains(out, "  nameserver:\n    - 8.8.8.8\n") {
			t.Errorf("%s: a UDP-capable WARP exit lost its plaintext resolvers:\n%s", preset, out)
		}
	}
}

// TestSubscriptionPsiphonDNSIsDoH pins the combination that leaked on 1.1.51.
//
// A subscription carrier does not make the exit UDP-capable: with Psiphon on,
// the exit is still the sidecar's TCP-only socks5. egressCarriesUDP used to
// return true on `connMode == "subscription"` before ever looking at
// psiphonMode, so the plaintext list survived and the core logged
//
//	[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using DIRECT
//
// on a loop — a DNS leak with the exit IP hidden, and the same shape the
// non-subscription Psiphon test above covers. Both must hold.
func TestSubscriptionPsiphonDNSIsDoH(t *testing.T) {
	geoHome(t)
	for _, preset := range []string{modeGlobal, modeCustom, modeBlacklist} {
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
			tunDevice: "XEHN-test", proxyMode: preset, connMode: "subscription",
			psiphonMode: true, dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
		}
		if egressCarriesUDP(o) {
			t.Fatalf("%s: subscription+Psiphon must not report UDP capability", preset)
		}
		var b strings.Builder
		writeDNSAndTun(&b, o, dnsEgressGroup(o))
		out := b.String()
		if !strings.Contains(out, "https://8.8.8.8/dns-query#SUB-EXIT") {
			t.Errorf("%s: default resolver is not the exit-pinned DoH:\n%s", preset, out)
		}
		for _, plain := range []string{"\n    - 8.8.8.8\n", "\n    - 1.1.1.1\n"} {
			if strings.Contains(out, plain) {
				t.Errorf("%s: plaintext resolver %q survives a TCP-only exit:\n%s",
					preset, strings.TrimSpace(plain), out)
			}
		}
	}
}

// TestSubscriptionWithoutPsiphonKeepsPlaintext is the guard on the fix above:
// a plain subscription may well carry UDP, so it must keep the user's resolvers
// exactly as written. Without this, the Psiphon fix would quietly turn every
// subscription session into DoH.
func TestSubscriptionWithoutPsiphonKeepsPlaintext(t *testing.T) {
	geoHome(t)
	o := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN-test", proxyMode: modeCustom, connMode: "subscription",
		dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
	}
	if !egressCarriesUDP(o) {
		t.Fatal("a subscription carrier without Psiphon must stay UDP-capable")
	}
	var b strings.Builder
	writeDNSAndTun(&b, o, dnsEgressGroup(o))
	if out := b.String(); !strings.Contains(out, "  nameserver:\n    - 8.8.8.8\n") {
		t.Errorf("subscription lost its plaintext resolvers:\n%s", out)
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
		// Any mainland endpoint counts, encrypted or not; what must never appear
		// here is a foreign resolver (checked above).
		if !strings.Contains(block, "223.6.6.6") && !strings.Contains(block, "223.5.5.5") &&
			!strings.Contains(block, "1.12.12.12") && !strings.Contains(block, "119.29.29.29") {
			t.Errorf("%s: proxy-server-nameserver has no mainland resolver:/n%s", c.name, block)
		}
	}
}

// TestSubscriptionBypassKeepsMainlandResolver pins the defect that made
// subscription+bypass resolve every mainland name through the exit.
//
// renderSubscriptionConfig assigns opts.dns a foreign-only default so a CDN
// front domain is not answered by a domestic resolver's dead Fastly edge. That
// assignment also made domesticDNSList() treat the list as a user choice, so it
// stopped returning the built-in mainland pair, haveCN went false, and the whole
// `nameserver-policy: "geosite:cn"` line vanished. Mainland names then went to
// the exit-pinned DoH while GEOIP,CN,DIRECT still decided the route — the
// "分流正常 but 大陆站点连通 6%" report from 1.1.51.
func TestSubscriptionBypassKeepsMainlandResolver(t *testing.T) {
	geoHome(t)
	opts := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN", connMode: "subscription", proxyMode: modeBypass,
		dnsLeak: true,
		customProxies: []ProxySpec{{
			Name: "HK-vless", Type: "vless",
			Fields: map[string]any{"server": "a.example", "port": 443},
		}},
		activeProxy: "HK-vless",
	}
	out, err := renderSubscriptionConfig(opts)
	if err != nil {
		t.Fatalf("renderSubscriptionConfig: %v", err)
	}
	cfg := string(out)

	if !strings.Contains(cfg, `"geosite:cn": https://223.6.6.6/dns-query`) {
		t.Fatalf("mainland names have no encrypted domestic resolver, so they either resolve through the exit or leak to the ISP:\n%s", cfg)
	}
	if !strings.Contains(cfg, `"geosite:geolocation-!cn": "https://8.8.8.8/dns-query#SUB-EXIT"`) {
		t.Fatalf("foreign names are not pinned to the exit:\n%s", cfg)
	}
	// The foreign default must still be the default resolver: a domestic entry
	// there would answer CDN front domains with an edge that fails TLS.
	if !strings.Contains(cfg, "  nameserver:\n    - https://8.8.8.8/dns-query#SUB-EXIT") {
		t.Fatalf("the default resolver is not the pinned DoH:\n%s", cfg)
	}
}

// TestSubscriptionUserDNSIsStillHonoured is the guard on the fix above: when the
// user really did configure a resolver list, the split must not invent a
// mainland entry behind their back.
func TestSubscriptionUserDNSIsStillHonoured(t *testing.T) {
	geoHome(t)
	opts := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN", connMode: "subscription", proxyMode: modeBypass,
		dnsLeak: true, dns: "9.9.9.9",
		customProxies: []ProxySpec{{
			Name: "HK-vless", Type: "vless",
			Fields: map[string]any{"server": "a.example", "port": 443},
		}},
		activeProxy: "HK-vless",
	}
	out, err := renderSubscriptionConfig(opts)
	if err != nil {
		t.Fatalf("renderSubscriptionConfig: %v", err)
	}
	if cfg := string(out); strings.Contains(cfg, `"geosite:cn": 223.5.5.5`) ||
		strings.Contains(cfg, `"geosite:cn": https://223.6.6.6/dns-query`) {
		t.Fatalf("an explicit user resolver list gained a mainland entry it never had:\n%s", cfg)
	}
}

// TestSubscriptionNonUDPNodeUsesDoHAcrossPresets pins the 1.1.60 subscription
// global-mode DNS leak fix: a trojan/vless WS node without udp:true has
// SupportUDP()=false in mihomo, so plaintext nameservers skip MATCH,SUB-EXIT
// and leak [UDP] mihomo --> 8.8.8.8:53 using DIRECT.
func TestSubscriptionNonUDPNodeUsesDoHAcrossPresets(t *testing.T) {
	geoHome(t)
	nodes := []ProxySpec{
		{
			Name: "US-trojan",
			Type: "trojan",
			Fields: map[string]any{
				"server":   "cf.0sm.com",
				"port":     443,
				"password": "pw",
				"network":  "ws",
				"tls":      true,
			},
		},
		{
			Name: "HK-vless-ws-udp",
			Type: "vless",
			Fields: map[string]any{
				"server":  "saas.sin.fan",
				"port":    443,
				"uuid":    "2b2bab64-aa92-40e8-938b-c19454088ed3",
				"network": "ws",
				"tls":     true,
				"udp":     true,
			},
		},
	}
	for _, active := range []string{"US-trojan", "HK-vless-ws-udp"} {
		for _, preset := range []string{modeGlobal, modeCustom, modeBlacklist, modeBypass} {
			o := options{
				mixedPort:     7890,
				apiPort:       9090,
				mtu:           1280,
				tunMode:       true,
				tunDevice:     "XEHN",
				connMode:      "subscription",
				proxyMode:     preset,
				dnsLeak:       true,
				customProxies: nodes,
				activeProxy:   active,
			}
			if egressCarriesUDP(o) {
				t.Fatalf("%s/%s: node must not be treated as UDP-capable", active, preset)
			}
			b, err := renderSubscriptionConfig(o)
			if err != nil {
				t.Fatalf("%s/%s: renderSubscriptionConfig: %v", active, preset, err)
			}
			cfg := string(b)
			if !strings.Contains(cfg, "  nameserver:\n    - https://8.8.8.8/dns-query#SUB-EXIT") {
				t.Fatalf("%s/%s: default nameserver must be exit-pinned DoH:\n%s", active, preset, cfg)
			}
			for _, plain := range []string{"\n    - 8.8.8.8\n", "\n    - 1.1.1.1\n"} {
				if strings.Contains(cfg, plain) {
					t.Fatalf("%s/%s: plaintext UDP resolver %q leaked into nameserver:\n%s",
						active, preset, strings.TrimSpace(plain), cfg)
				}
			}
			validateConfigWithCoreIfPresent(t, cfg)
		}
	}
}

// TestSubscriptionOpenVPNDNSIsDoH pins the leak measured on 1.1.62.
//
// The OpenVPN outbound declares udp: true but its transport is TCP-only, so
// mihomo's SupportUDP() answers true, the resolver's IP-CIDR rule matches, the
// datagram is dropped, and the rule loop falls through to DIRECT. Measured with
// subscription + OpenVPN + TUN, global preset:
//
//	CORE [UDP] mihomo --> 8.8.8.8:53 match Match using SUB-EXIT[OpenVPN Exit]
//
// while the exit was in Japan and ipspot reported 219.150.188.233 / .17 / .29
// (China Telecom, Henan) as the resolvers. egressCarriesUDP used to short-cut
// `connMode == "subscription" && openvpnMode` to true, on the assumption that a
// subscription carrier makes the exit UDP-capable. The carrier is irrelevant:
// the exit is the OpenVPN outbound, and it has no datagram path.
func TestSubscriptionOpenVPNDNSIsDoH(t *testing.T) {
	geoHome(t)
	for _, preset := range []string{modeGlobal, modeCustom, modeBlacklist} {
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
			tunDevice: "XEHN-test", proxyMode: preset, connMode: "subscription",
			openvpnMode: true, dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
		}
		if egressCarriesUDP(o) {
			t.Fatalf("%s: subscription+OpenVPN must not report UDP capability", preset)
		}
		var b strings.Builder
		writeDNSAndTun(&b, o, dnsEgressGroup(o))
		out := b.String()
		if !strings.Contains(out, "https://8.8.8.8/dns-query#") {
			t.Errorf("%s: default resolver is not the exit-pinned DoH:/n%s", preset, out)
		}
		for _, plain := range []string{"\n    - 8.8.8.8\n", "\n    - 1.1.1.1\n"} {
			if strings.Contains(out, plain) {
				t.Errorf("%s: plaintext resolver %q survives a TCP-only exit:/n%s",
					preset, strings.TrimSpace(plain), out)
			}
		}
	}
}

// TestWARPOpenVPNDNSIsDoH covers the same exit reached without a subscription
// carrier. The bug was guarded behind `connMode == "subscription"`, so the WARP
// path returned true at the bottom of the function and leaked the same way.
func TestWARPOpenVPNDNSIsDoH(t *testing.T) {
	o := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN-test", proxyMode: modeGlobal,
		openvpnMode: true, dnsLeak: true, dns: "8.8.8.8, 1.1.1.1",
	}
	if egressCarriesUDP(o) {
		t.Fatal("WARP+OpenVPN must not report UDP capability: the OpenVPN outbound is TCP-only")
	}
}

// TestOpenVPNDoesNotMaskPsiphon keeps the precedence honest. Both replace the
// exit, both are TCP-only, and neither may let the other's branch decide.
func TestOpenVPNDoesNotMaskPsiphon(t *testing.T) {
	o := options{
		mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true,
		tunDevice: "XEHN-test", proxyMode: modeGlobal, connMode: "subscription",
		openvpnMode: true, psiphonMode: true, dnsLeak: true,
	}
	if egressCarriesUDP(o) {
		t.Fatal("psiphon+openvpn must not report UDP capability")
	}
}
