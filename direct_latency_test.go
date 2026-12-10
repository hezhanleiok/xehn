package main

import (
	"regexp"
	"strings"
	"testing"
)

// directLatency runs on the idle tick, and "idle" includes the whole window
// between clicking connect and the tunnel verifying: st.Connected stays false
// until the session is live, so the status loop keeps measuring "the machine
// itself" while the core is already up and the TUN adapter is already routing.
//
// Probing 223.5.5.5:443 in that window means our own readout hits our own
// dnsGuardDoHBlockRules, which REJECTs that address on purpose so a browser
// cannot silently upgrade the host resolver to DoH. Measured on 1.1.61:
// `198.18.0.1 --> 223.5.5.5:443 ... using REJECT` at 14:04:33, :35, :37, :39
// and :41 — once every two seconds for the length of the TUN connect, then
// stopping the moment the session went live.
//
// The probe list must stay off the block list. This test reads the literal list
// rather than the whole function so the explanatory comment above the code can
// name the blocked address without tripping it.
func TestDirectLatencyAvoidsBlockedDoHResolvers(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	re := regexp.MustCompile(`func directLatency\(\) int64 \{\s*for _, addr := range \[\]string\{([^}]*)\}`)
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatal("could not locate the probe list inside directLatency; if the loop was restructured, update this test rather than deleting it")
	}
	probes := m[1]

	// These are exactly the addresses dnsGuardDoHBlockRules builds its REJECT
	// expression from (client.go, the loop over blockedDoHResolvers).
	for _, blocked := range []string{"223.5.5.5", "119.29.29.29", "2400:3200::1", "2402:4e00::"} {
		if strings.Contains(probes, blocked) {
			t.Fatalf("directLatency probes %s, which our own DoH block rule REJECTs: every idle tick during a connect logs a REJECT and the tile measures nothing", blocked)
		}
	}
	if !strings.Contains(probes, "223.6.6.6") {
		t.Fatalf("directLatency lost its AliDNS probe; 223.6.6.6 is the secondary address that serves the same anycast and stays off the block list")
	}
}
