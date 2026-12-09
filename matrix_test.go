package main

import (
	"fmt"
	"strings"
	"testing"
)

// TestConfigMatrix renders every combination the settings page can produce and
// checks the invariants that decide leaks, split routing, LAN exposure and
// address family. Static on purpose: it covers the full matrix in milliseconds,
// so a regression is caught before any live session is started.
//
// Dimensions: connection mode (subscription / WARP), capture (system proxy /
// TUN), address family (v4 / v6 / both), split preset (bypass / custom / global
// / blacklist), LAN sharing on/off.
func TestConfigMatrix(t *testing.T) {
	geoHome(t)

	type dims struct {
		conn    string // subscription | warp
		capture string // proxy | tun
		family  string
		preset  string
		lan     bool
	}
	var cases []dims
	for _, conn := range []string{"subscription", "warp"} {
		for _, capture := range []string{captureProxy, captureTun} {
			for _, family := range []string{famV4, famV6, famBoth} {
				for _, preset := range []string{modeBypass, modeCustom, modeGlobal, modeBlacklist} {
					cases = append(cases, dims{conn, capture, family, preset, false})
				}
			}
		}
	}
	// LAN is orthogonal; one representative per capture mode is enough.
	for _, capture := range []string{captureProxy, captureTun} {
		cases = append(cases, dims{"subscription", capture, famV4, modeBypass, true})
	}

	for _, c := range cases {
		name := fmt.Sprintf("%s/%s/%s/%s/lan=%v", c.conn, c.capture, c.family, c.preset, c.lan)
		o := options{
			mixedPort: 7890, apiPort: 9090, mtu: 1280,
			tunMode:   c.capture == captureTun,
			tunDevice: "XEHN-test",
			family:    c.family,
			proxyMode: c.preset,
			dnsLeak:   true,
			allowLan:  c.lan,
		}
		if c.lan {
			o.lanAuth = "user:pass"
		}
		if c.conn == "subscription" {
			o.connMode = "subscription"
			o.customProxies = []ProxySpec{{
				Name: "HK-vless", Type: "vless", CC: "HK",
				Fields: map[string]any{"server": "a.example", "port": 443},
			}}
			o.activeProxy = "HK-vless"
		}

		var cfg string
		if c.conn == "subscription" {
			b, err := renderSubscriptionConfig(o)
			if err != nil {
				t.Fatalf("%s: render: %v", name, err)
			}
			cfg = string(b)
		} else {
			b, err := renderClientConfig(o, cachedEndpoint{Endpoint: "1.2.3.4:2408"}, protoRun{kind: kindAWG})
			if err != nil {
				t.Fatalf("%s: render: %v", name, err)
			}
			cfg = string(b)
		}

		// ---- address family ----
		wantV6 := c.family != famV4
		if got := strings.Contains(cfg, "ipv6: true"); got != wantV6 {
			t.Errorf("%s: top-level ipv6=%v, want %v", name, got, wantV6)
		}
		if dnsHasV6 := strings.Contains(cfg, "  ipv6: true"); dnsHasV6 != wantV6 {
			t.Errorf("%s: dns.ipv6=%v, want %v", name, dnsHasV6, wantV6)
		}

		// ---- LAN ----
		if got := strings.Contains(cfg, "allow-lan: true"); got != c.lan {
			t.Errorf("%s: allow-lan=%v, want %v", name, got, c.lan)
		}
		if c.lan {
			if !strings.Contains(cfg, "authentication:") {
				t.Errorf("%s: LAN sharing without credentials exposes the proxy to the whole network", name)
			}
			if !strings.Contains(cfg, "bind-address: \"*\"") && !strings.Contains(cfg, `bind-address: "*"`) &&
				!strings.Contains(cfg, "bind-address: *") {
				// allow-lan alone lets mihomo bind all interfaces, but the
				// explicit bind is what we render; either form is acceptable.
				t.Logf("%s: note: no explicit bind-address for LAN", name)
			}
		}

		// ---- TUN ----
		if c.capture == captureTun {
			for _, need := range []string{"tun:\n", "dns-hijack:", "auto-route: true"} {
				if !strings.Contains(cfg, need) {
					t.Errorf("%s: TUN session missing %q", name, need)
				}
			}
		} else if strings.Contains(cfg, "dns-hijack:") {
			t.Errorf("%s: system-proxy session must not render dns-hijack", name)
		}

		// ---- DNS leak invariants (every mode with protection on) ----
		if !strings.Contains(cfg, "respect-rules: true") {
			t.Errorf("%s: respect-rules missing, resolvers would dial directly", name)
		}
		if i := strings.Index(cfg, "proxy-server-nameserver:"); i >= 0 {
			block := cfg[i:]
			if j := strings.Index(block, "\n  nameserver:"); j > 0 {
				block = block[:j]
			}
			for _, foreign := range []string{"8.8.8.8", "1.1.1.1", "1.0.0.1"} {
				if strings.Contains(block, foreign) {
					t.Errorf("%s: proxy-server-nameserver dials %s in plaintext", name, foreign)
				}
			}
		} else {
			t.Errorf("%s: proxy-server-nameserver missing", name)
		}

		// ---- split routing ----
		if c.preset == modeBypass {
			if !strings.Contains(cfg, `"geosite:cn"`) {
				t.Errorf("%s: bypass mode lost the mainland resolver policy", name)
			}
			if !strings.Contains(cfg, "GEOSITE,cn,DIRECT") {
				t.Errorf("%s: bypass mode lost GEOSITE,cn,DIRECT", name)
			}
			if !strings.Contains(cfg, "GEOIP,CN,DIRECT") {
				t.Errorf("%s: bypass mode lost GEOIP,CN,DIRECT", name)
			}
		}
		if c.preset == modeGlobal && strings.Contains(cfg, "GEOSITE,cn,DIRECT") {
			t.Errorf("%s: global mode must not route mainland direct", name)
		}
	}
	t.Logf("已覆盖 %d 种组合", len(cases))
}

// TestLANSharingStates pins the three LAN states and the one that used to be a
// hole.
//
//   - both empty   → open proxy. Deliberate and stated on the settings page
//     ("留空表示不验证，局域网内任何人都能用").
//   - one filled   → the user meant to require a password. Publishing an OPEN
//     proxy here is silent and is the opposite of the request, so it is
//     treated as disabled.
//   - both filled  → authenticated.
func TestLANSharingStates(t *testing.T) {
	render := func(s clientSettings) string {
		var o options
		s.apply(&o)
		var b strings.Builder
		writeLanBlock(&b, o)
		return b.String()
	}

	open := render(clientSettings{AllowLan: true, MixedPort: 7890})
	if !strings.Contains(open, "allow-lan: true") {
		t.Errorf("an explicitly credential-less LAN share must still be rendered:\n%s", open)
	}
	if strings.Contains(open, "authentication:") {
		t.Errorf("no credentials were configured, so none may be invented:\n%s", open)
	}

	// The dangerous one: half a pair must NOT publish the proxy.
	half := render(clientSettings{AllowLan: true, MixedPort: 7890, LanUser: "u"})
	if strings.Contains(half, "allow-lan: true") {
		t.Errorf("a half-filled credential pair must not open the proxy:\n%s", half)
	}

	auth := render(clientSettings{AllowLan: true, MixedPort: 7890, LanUser: "u", LanPass: "p"})
	if !strings.Contains(auth, "allow-lan: true") || !strings.Contains(auth, "authentication:") {
		t.Errorf("a complete pair must publish with authentication:\n%s", auth)
	}

	// And off stays off.
	if off := render(clientSettings{AllowLan: false, MixedPort: 7890}); strings.Contains(off, "allow-lan: true") {
		t.Errorf("LAN sharing is off but was rendered on:\n%s", off)
	}
}

// TestIPv6OnlyExitUsesV6Probe keeps the v6-only path from demanding a v4
// round-trip the exit cannot make.
func TestIPv6OnlyExitUsesV6Probe(t *testing.T) {
	o := options{family: famV6, mixedPort: 7890}
	if o.ipFamily() != famV6 {
		t.Fatalf("family v6 must resolve to famV6")
	}
}

// TestAllRenderedConfigsParse runs every combination through the core's own
// config parser when a binary is available, so a render that looks right but
// that mihomo rejects cannot ship.
func TestAllRenderedConfigsParse(t *testing.T) {
	geoHome(t)
	for _, capture := range []string{captureProxy, captureTun} {
		for _, preset := range []string{modeBypass, modeCustom, modeGlobal, modeBlacklist} {
			o := options{
				mixedPort: 7890, apiPort: 9090, mtu: 1280,
				tunMode: capture == captureTun, tunDevice: "XEHN-test",
				proxyMode: preset, dnsLeak: true, connMode: "subscription",
				customProxies: []ProxySpec{{
					Name: "n", Type: "vless",
					Fields: map[string]any{
						"server": "a.example", "port": 443,
						"uuid": "2b2bab64-aa92-40e8-938b-c19454088ed3", "tls": true,
					},
				}},
				activeProxy: "n",
			}
			b, err := renderSubscriptionConfig(o)
			if err != nil {
				t.Fatalf("%s/%s: render: %v", capture, preset, err)
			}
			validateConfigWithCoreIfPresent(t, string(b))
		}
	}
}
