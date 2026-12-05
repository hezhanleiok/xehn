package engine

import (
	"context"
	"testing"
	"time"
)

func TestProbeEgressHealthPsiphonWithoutMihomoPorts(t *testing.T) {
	origProbe := probePsiphonSocksFn
	t.Cleanup(func() { probePsiphonSocksFn = origProbe })

	dir := t.TempDir()
	e := NewEngine(dir)
	wb := e.warpBackendOf()
	if wb == nil {
		t.Fatalf("expected warpBackend on NewEngine")
	}

	// Exact WARP+Psiphon condition: subPorts is nil (no mihomo), subEgressKind == "psiphon".
	wb.mu.Lock()
	wb.subPorts = nil
	wb.subEgressKind = "psiphon"
	wb.psiphonSocksFn = func() string { return "127.0.0.1:45678" }
	wb.mu.Unlock()

	var gotAddr string
	var gotTimeout time.Duration
	probePsiphonSocksFn = func(ctx context.Context, socksAddr string, timeout time.Duration) (string, string, bool) {
		gotAddr = socksAddr
		gotTimeout = timeout
		return "13.214.55.10", "SG", true
	}

	ip, ok := e.probeEgressHealth(8 * time.Second)
	if !ok || ip != "13.214.55.10" {
		t.Fatalf("probeEgressHealth in WARP+Psiphon must succeed via SOCKS5, got ok=%v ip=%q", ok, ip)
	}
	if gotAddr != "127.0.0.1:45678" || gotTimeout != 8*time.Second {
		t.Fatalf("unexpected SOCKS5 probe args: addr=%q timeout=%v", gotAddr, gotTimeout)
	}

	// Empty IP or probe failure must report unhealthy.
	probePsiphonSocksFn = func(ctx context.Context, socksAddr string, timeout time.Duration) (string, string, bool) {
		return "", "SG", false
	}
	if ip, ok := e.probeEgressHealth(5 * time.Second); ok || ip != "" {
		t.Fatalf("failed SOCKS5 probe must report false, got ok=%v ip=%q", ok, ip)
	}

	// Empty SOCKS5 address (psiphon not ready) must report unhealthy without invoking probe.
	wb.mu.Lock()
	wb.psiphonSocksFn = func() string { return "" }
	wb.mu.Unlock()
	if ip, ok := e.probeEgressHealth(5 * time.Second); ok || ip != "" {
		t.Fatalf("empty psiphon SOCKS5 address must return false, got ok=%v ip=%q", ok, ip)
	}

	// Non-psiphon overlay without mihomo ports falls back cleanly to subExitMixedPort check.
	called := false
	probePsiphonSocksFn = func(ctx context.Context, socksAddr string, timeout time.Duration) (string, string, bool) {
		called = true
		return "1.2.3.4", "US", true
	}
	wb.mu.Lock()
	wb.subEgressKind = "openvpn"
	wb.psiphonSocksFn = func() string { return "127.0.0.1:45678" }
	wb.mu.Unlock()
	if _, ok := e.probeEgressHealth(5 * time.Second); ok {
		t.Fatalf("openvpn without subPorts must return false")
	}
	if called {
		t.Fatalf("openvpn mode must not invoke Psiphon SOCKS5 probe")
	}

	// Pure WARP / non-overlay mode must return false.
	wb.mu.Lock()
	wb.subEgressKind = ""
	wb.mu.Unlock()
	if _, ok := e.probeEgressHealth(5 * time.Second); ok {
		t.Fatalf("empty egress kind must return false")
	}
}

func TestCountersTrustworthyWithMihomoSubPorts(t *testing.T) {
	e := NewEngine(t.TempDir())
	wb := e.warpBackendOf()
	if wb == nil {
		t.Fatalf("expected warpBackend on NewEngine")
	}
	wb.mu.Lock()
	wb.subPorts = &subPorts{api: 19090, mixed: 17890, group: "订阅出口"}
	wb.subEgressKind = "psiphon"
	wb.mu.Unlock()
	if !wb.CountersTrustworthy() {
		t.Fatalf("订阅模式下 mihomo 接管 tun 时 CountersTrustworthy 必须为 true")
	}
}
