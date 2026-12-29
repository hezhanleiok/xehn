package main

import (
	"net/netip"
	"testing"
	"time"
)

func TestScanKeyForIsolatesMASQUEMMFromWWarp(t *testing.T) {
	if got := scanKeyFor(options{proto: protoMASQUE}); got != protoMASQUE {
		t.Fatalf("plain masque scanKeyFor = %q, want %q", got, protoMASQUE)
	}
	if got := scanKeyFor(options{
		proto:      protoMASQUE,
		through:    "162.159.198.1:443",
		outerProto: protoMASQUE,
		innerProto: protoMASQUE,
	}); got != protoMASQUEMASQUE {
		t.Fatalf("masque-mm scanKeyFor = %q, want %q", got, protoMASQUEMASQUE)
	}
	if got := scanKeyFor(options{
		proto:      protoWG,
		through:    "162.159.192.1:2408",
		outerProto: protoWG,
		innerProto: protoAWG,
	}); got != protoWWarp {
		t.Fatalf("wwarp scanKeyFor = %q, want %q", got, protoWWarp)
	}
}

func TestMihomoInnerNameMatchesChainOuterProtocol(t *testing.T) {
	masqueRun := mustParseProto(protoMASQUE)
	wgRun := mustParseProto(protoWG)
	outerMasque := &nest{run: mustParseProto(protoMASQUE)}
	outerWG := &nest{run: mustParseProto(protoWG)}

	if got := mihomoInnerName(masqueRun, nil); got != "MASQUE H3 WARP" {
		t.Fatalf("direct masque mihomoInnerName = %q, want MASQUE H3 WARP", got)
	}
	if got := mihomoInnerName(masqueRun, outerMasque); got != "MASQUE H3 WARP-in-MASQUE" {
		t.Fatalf("masque-mm mihomoInnerName = %q, want MASQUE H3 WARP-in-MASQUE", got)
	}
	if got := mihomoInnerName(wgRun, outerWG); got != "WG WARP-in-WARP" {
		t.Fatalf("wwarp mihomoInnerName = %q, want WG WARP-in-WARP", got)
	}
}

func TestBetterEndpointSameHostPrefers443(t *testing.T) {
	origMode := endpointRankMode
	endpointRankMode = rankSpeed
	defer func() { endpointRankMode = origMode }()

	// Within the same Anycast host and speed tier + <=35ms RTT delta, port 443
	// must beat shaped alternate ports such as 8443/1701.
	p443 := cachedEndpoint{Endpoint: "162.159.198.1:443", TunPingMS: 220, Speed: 8.0}
	p8443 := cachedEndpoint{Endpoint: "162.159.198.1:8443", TunPingMS: 205, Speed: 9.5}
	if !betterEndpoint(p443, p8443) || betterEndpoint(p8443, p443) {
		t.Fatalf("expected same-host 443 within tier to beat 8443")
	}

	// Across a clear speed tier (>= speedTierRatio), throughput still wins.
	fastAlt := cachedEndpoint{Endpoint: "162.159.198.2:4443", TunPingMS: 220, Speed: 25.0}
	if !betterEndpoint(fastAlt, p443) {
		t.Fatalf("expected >= speedTierRatio endpoint to outrank 443")
	}
}

func TestProbeTargetsMASQUEPortMajor(t *testing.T) {
	ips := []netip.Addr{
		netip.MustParseAddr("162.159.198.1"),
		netip.MustParseAddr("162.159.198.2"),
	}
	ports := []int{443, 4443, 8443}
	got := probeTargets(mustParseProto(protoMASQUE), false, ips, ports)
	if len(got) != len(ips)*len(ports) {
		t.Fatalf("len(probeTargets) = %d, want %d", len(got), len(ips)*len(ports))
	}
	if got[0].ip != ips[0] || got[0].port != 443 || got[1].ip != ips[1] || got[1].port != 443 {
		t.Fatalf("expected port 443 across all IPs first, got %+v", got[:2])
	}
	if masqueEndpointPorts[0] != 443 {
		t.Fatalf("masqueEndpointPorts[0] = %d, want 443", masqueEndpointPorts[0])
	}
}

func TestMASQUEInitialFlowControlWindows(t *testing.T) {
	qcfg := masqueQUICConfig(5 * time.Second)
	if qcfg.InitialStreamReceiveWindow < 2<<20 || qcfg.MaxStreamReceiveWindow < 16<<20 {
		t.Fatalf("stream receive windows too small: init=%d max=%d", qcfg.InitialStreamReceiveWindow, qcfg.MaxStreamReceiveWindow)
	}
	if qcfg.InitialConnectionReceiveWindow < 4<<20 || qcfg.MaxConnectionReceiveWindow < 32<<20 {
		t.Fatalf("connection receive windows too small: init=%d max=%d", qcfg.InitialConnectionReceiveWindow, qcfg.MaxConnectionReceiveWindow)
	}
}
