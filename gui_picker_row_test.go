//go:build windows

package main

import (
	"strings"
	"testing"
)

// TestVPNNodeRowColumnsDoNotOverlap pins the geometry the picker used to get
// wrong: the name box ended at w-34-124 while the latency label was anchored at
// w-150, so the two boxes overlapped by ~16px and every long slot name ran into
// the numbers. Column edges now come from one function, and this asserts the
// invariants that make "no overlap" true for any row width the popup uses.
func TestVPNNodeRowColumnsDoNotOverlap(t *testing.T) {
	for _, w := range []float64{320, 400, 428, 440, 520} {
		g := vpnNodeRowColumns(0, w)
		if g.rightmostNameEdge > g.leftmostLatencyEdge {
			t.Fatalf("w=%v: name ends at %v, latency starts at %v (overlap)",
				w, g.rightmostNameEdge, g.leftmostLatencyEdge)
		}
		// Same gap everywhere: the old layout's complaint was that speed and
		// latency were crammed together while the middle of the row was empty.
		gaps := []float64{
			g.protoX - (g.nameX + g.nameW),
			g.latX - (g.protoX + g.protoW),
			g.speedX - (g.latX + g.latW),
			g.checkX - (g.speedX + g.speedW),
		}
		for i, gap := range gaps {
			if gap < 7.9 || gap > 8.1 {
				t.Fatalf("w=%v gap[%d] = %v, want ~8", w, i, gap)
			}
		}
		if g.checkX+g.checkW > w {
			t.Fatalf("w=%v: check box ends at %v, past the row edge", w, g.checkX+g.checkW)
		}
	}
}

// TestVPNNodeTransportLabel pins the new UDP/TCP field. It must come from the
// profile's proto and never from a guess: an empty proto is dialled as tcp
// (parseOVPNProfile defaults it), so that is what the picker must claim.
func TestVPNNodeTransportLabel(t *testing.T) {
	cases := []struct{ proto, want string }{
		{"tcp", "tcp"},
		{"udp", "udp"},
		{"TCP", "tcp"},
		{"UDP", "udp"},
		{" udp ", "udp"},
		{"", "tcp"},
		{"sctp", "tcp"},
	}
	for _, c := range cases {
		if got := (vpnGateNode{Proto: c.proto}).transport(); got != c.want {
			t.Fatalf("transport(%q) = %q, want %q", c.proto, got, c.want)
		}
	}
}

// TestVPNNodeRowTextColumns checks the three right-hand labels are independent:
// a node that was never probed shows 未检测 for latency and NOTHING for speed,
// instead of the old combined string that forced "0KB/s" onto an untested node.
func TestVPNNodeRowTextColumns(t *testing.T) {
	untested := vpnGateNode{Proto: "tcp"}
	if got := vpnNodeLatencyText(untested); got != tr("未检测") {
		t.Fatalf("untested latency = %q", got)
	}
	if got := vpnNodeSpeedText(untested); got != "" {
		t.Fatalf("untested speed = %q, want empty", got)
	}

	failed := vpnGateNode{Proto: "tcp", ProbeState: "fail"}
	if got := vpnNodeLatencyText(failed); got != tr("超时") {
		t.Fatalf("failed latency = %q", got)
	}
	if got := vpnNodeSpeedText(failed); got != "" {
		t.Fatalf("failed speed = %q, want empty", got)
	}

	ok := vpnGateNode{Proto: "udp", ProbeState: "ok", ProbeMS: 31, MeasuredBps: 420 * 1024}
	if got := vpnNodeLatencyText(ok); got != "31ms" {
		t.Fatalf("ok latency = %q, want 31ms", got)
	}
	if got := vpnNodeSpeedText(ok); !strings.Contains(got, "420KB/s") {
		t.Fatalf("ok speed = %q, want 420KB/s", got)
	}

	// A probe that passed but measured nothing must not print 0KB/s: the
	// handshake test can succeed on a relay too slow to fill the download
	// window, and "0KB/s" reads as "measured zero" rather than "not measured".
	slow := vpnGateNode{ProbeState: "ok", ProbeMS: 900}
	if got := vpnNodeSpeedText(slow); got != "" {
		t.Fatalf("unmeasured speed = %q, want empty", got)
	}
}
