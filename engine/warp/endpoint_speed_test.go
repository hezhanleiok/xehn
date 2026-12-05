package warp

import (
	"context"
	"net"
	"runtime"
	"testing"
)

type spyProtector struct {
	fds []int
}

func (s *spyProtector) Protect(fd int) bool {
	s.fds = append(s.fds, fd)
	return true
}

func TestSeedProbeSpeedIPRejectsInvalidAndPrivate(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	probeSpeedIP.Store("")
	t.Cleanup(func() { probeSpeedIP.Store(prev) })

	for _, bad := range []string{"", "not-an-ip", "127.0.0.1", "10.0.0.1", "192.168.1.1", "0.0.0.0", "2606:4700::1"} {
		if got := seedProbeSpeedIP(bad); got != "" {
			t.Fatalf("seedProbeSpeedIP(%q) = %q, want empty", bad, got)
		}
	}

	if got := resolveProbeSpeedIP(context.Background(), nil); got != probeSpeedFallbackIPv4 {
		t.Fatalf("resolveProbeSpeedIP fallback = %q, want %q", got, probeSpeedFallbackIPv4)
	}

	if got := seedProbeSpeedIP("172.66.0.218"); got != "172.66.0.218" {
		t.Fatalf("seedProbeSpeedIP valid = %q, want 172.66.0.218", got)
	}
	if got := resolveProbeSpeedIP(context.Background(), nil); got != "172.66.0.218" {
		t.Fatalf("resolveProbeSpeedIP cached = %q, want 172.66.0.218", got)
	}
}

func TestLookupProbeSpeedIPRespectsActiveTunFD(t *testing.T) {
	prev, _ := probeSpeedIP.Load().(string)
	prevFD := tunFD
	probeSpeedIP.Store("")
	tunFD = 186
	t.Cleanup(func() {
		probeSpeedIP.Store(prev)
		tunFD = prevFD
	})

	// When tunFD > 0 and no trusted tunnel DNS has seeded probeSpeedIP yet,
	// lookupProbeSpeedIP must immediately return the fallback IP instead of
	// leaking host DNS into an unconnected system VPN fd.
	if got := lookupProbeSpeedIP(); got != probeSpeedFallbackIPv4 {
		t.Fatalf("lookupProbeSpeedIP with tunFD>0 = %q, want %q", got, probeSpeedFallbackIPv4)
	}
}

func TestBuildWARPBaseParamsProtocols(t *testing.T) {
	if _, ok := BuildWARPBaseParams("masque", "162.159.192.1:443", 1280); ok {
		t.Fatal("masque 不支持 mihomo wireguard 出站，不应构造 WARPBaseParams")
	}
	if _, ok := BuildWARPBaseParams("wwarp", "8.6.112.100:2408", 1280); ok {
		t.Fatal("wwarp 不支持直接移交 mihomo 单层 wireguard 出站")
	}
	if _, ok := BuildWARPBaseParams("awg", "", 1280); ok {
		t.Fatal("空端点不应构造 WARPBaseParams")
	}
	wbAWG, ok := BuildWARPBaseParams("awg", "8.6.112.100:2408", 1280)
	if !ok || wbAWG.Jc <= 0 || wbAWG.PrivateKey == "" || wbAWG.PeerPublicKey == "" || wbAWG.Endpoint != "8.6.112.100:2408" {
		t.Fatalf("awg BuildWARPBaseParams failed: ok=%v %+v", ok, wbAWG)
	}
	wbWG, ok := BuildWARPBaseParams("wg", "8.6.112.100:2408", 1360)
	if !ok || wbWG.Jc != 0 || wbWG.MTU != 1360 {
		t.Fatalf("wg BuildWARPBaseParams should keep Jc=0 & MTU=1360: ok=%v %+v", ok, wbWG)
	}
	sess := NewHandoffSession("awg", "8.6.112.100:2408")
	if sess.Endpoint != "8.6.112.100:2408" || sess.UnderlayProto != "awg" || sess.tn != nil {
		t.Fatalf("unexpected handoff session: %+v", sess)
	}
	sess.Close()
}

func TestProtectControlProtectsOutboundAndSkipsLoopback(t *testing.T) {
	if shouldProtectAddress("127.0.0.1:42039") {
		t.Fatal("127.0.0.1 loopback should skip protect")
	}
	if shouldProtectAddress("[::1]:1080") {
		t.Fatal("::1 loopback should skip protect")
	}
	for _, addr := range []string{"", ":0", "0.0.0.0:0", "8.6.112.100:2408", "[2606:4700::1]:2408"} {
		if !shouldProtectAddress(addr) {
			t.Fatalf("address %q must call protectControl", addr)
		}
	}

	prev := currentProtector()
	spy := &spyProtector{}
	SetProtector(spy)
	t.Cleanup(func() { SetProtector(prev) })

	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer pc.Close()
	raw, err := pc.(*net.UDPConn).SyscallConn()
	if err != nil {
		t.Fatalf("syscall conn: %v", err)
	}

	if err := ProtectControl("tcp", "127.0.0.1:42039", raw); err != nil {
		t.Fatalf("loopback ProtectControl err: %v", err)
	}
	if len(spy.fds) != 0 {
		t.Fatalf("loopback address should skip Protect(), got %v", spy.fds)
	}

	if err := ProtectControl("udp", ":0", raw); err != nil {
		t.Fatalf("wildcard listen ProtectControl err: %v", err)
	}
	if err := ProtectControl("udp", "8.6.112.100:2408", raw); err != nil {
		t.Fatalf("outbound ProtectControl err: %v", err)
	}
	if runtime.GOOS == "android" && len(spy.fds) != 2 {
		t.Fatalf("expected 2 Protect calls on Android, got %d", len(spy.fds))
	}
}
