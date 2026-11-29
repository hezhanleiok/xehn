package warp

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	ovpn "github.com/xhwarp/android-engine/third_party/mihomo/openvpn"
)

// 隧道内验证是「节点到底有没有在转发 IP 包」的唯一证据，它自己绝不能 panic
// 或者把「没办法验证」说成「验证通过」。
func TestVerifyOpenVPNInBandNilClient(t *testing.T) {
	ip, country, ok, reason := verifyOpenVPNInBand(context.Background(), nil, nil, 0)
	if ok {
		t.Fatal("没有 client 时不能返回通过")
	}
	if ip != "" || country != "" {
		t.Fatalf("失败时不该带出出口信息，得到 ip=%q country=%q", ip, country)
	}
	if !strings.Contains(reason, "客户端") {
		t.Fatalf("失败原因要能看出是哪一步，得到 %q", reason)
	}
}

// 节点没有下发 IPv4 ifconfig 时，OpenVPN 出口根本无法建 tun：必须明确报出来，
// 而不是让上层拿到一个「出口为空」的成功结果。
func TestOpenVPNTunFromPushRejectsMissingV4(t *testing.T) {
	for _, push := range []*ovpn.PushReply{nil, {}} {
		tun := openVPNTunFromPush(push)
		if tun.Address != "" {
			t.Fatalf("没有 v4 ifconfig 时不该有地址，得到 %q", tun.Address)
		}
		if tun.MTU <= 0 {
			t.Fatalf("MTU 兜底值不能是 0（gVisor 一个包都发不出去），得到 %d", tun.MTU)
		}
	}
}

// 出方向：tun 上的本机地址必须被换成节点下发的地址，回来时再换回去 ——
// 这是「系统拒绝配 10.211.x.x」那条妥协的唯一正确做法。
// 顺便确认校验和真的被重算了（只改地址不改校验和，节点会直接丢包）。
func TestPumpAddressRewriteRoundTrip(t *testing.T) {
	local := netip.MustParseAddr("192.0.2.111")
	peer := netip.MustParseAddr("10.211.1.241")
	src, _ := ipv4AddrBytes(local)

	// 一个最小的 TCP SYN（20 字节 IP 头 + 20 字节 TCP 头）。
	pkt := buildTCPSyn(src, dst4(t, "1.1.1.1"), 40000, 443)

	// 出方向：源地址 local → peer
	if !rewriteIPv4Addr(pkt, true, local, peer) {
		t.Fatal("出方向地址替换没有命中")
	}
	if got := addrAt(pkt, 12); got != peer {
		t.Fatalf("出方向源地址应为 %s，得到 %s", peer, got)
	}
	if !ipv4HeaderChecksumOK(pkt) {
		t.Fatal("出方向 IPv4 头校验和没重算")
	}
	if !tcpChecksumOK(pkt) {
		t.Fatal("出方向 TCP 校验和没重算")
	}

	// 入方向是节点发回来的包：源 = 目标服务器，目的 = 节点下发的地址。
	back := buildTCPSyn(dst4(t, "1.1.1.1"), dst4(t, peer.String()), 443, 40000)
	back[33] = 0x12 // SYN-ACK
	fixTCPChecksum(back[20:], dst4(t, "1.1.1.1"), dst4(t, peer.String()))
	fixIPv4HeaderChecksum(back)
	if !rewriteIPv4Addr(back, false, peer, local) {
		t.Fatal("入方向地址替换没有命中")
	}
	if got := addrAt(back, 16); got != local {
		t.Fatalf("入方向目的地址应为 %s，得到 %s", local, got)
	}
	if !ipv4HeaderChecksumOK(back) || !tcpChecksumOK(back) {
		t.Fatal("入方向校验和没重算")
	}
}

// 不相干的报文不能被改动：容器里跑着全系统流量，误改一个字节都是灾难。
func TestPumpAddressRewriteIgnoresOtherPackets(t *testing.T) {
	pkt := buildTCPSyn(dst4(t, "192.0.2.111"), dst4(t, "1.1.1.1"), 1234, 443)
	before := append([]byte(nil), pkt...)
	if rewriteIPv4Addr(pkt, true, netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("10.9.9.9")) {
		t.Fatal("源地址不匹配时不该返回 true")
	}
	for i := range pkt {
		if pkt[i] != before[i] {
			t.Fatalf("不匹配的报文被改了：字节 %d %#x -> %#x", i, before[i], pkt[i])
		}
	}
}

// keepalive 间隔是「NAT 映射被回收」的唯一防线，改动必须在评审里看到。
func TestOpenVPNKeepaliveConstant(t *testing.T) {
	if openvpnKeepalive != 10*time.Second {
		t.Fatalf("openvpnKeepalive 变了：%v", openvpnKeepalive)
	}
}

// ---- 测试用的小工具 ----

func dst4(t *testing.T, s string) [4]byte {
	t.Helper()
	a := netip.MustParseAddr(s)
	if !a.Is4() {
		t.Fatalf("%s 不是 IPv4", s)
	}
	return a.As4()
}

func addrAt(pkt []byte, off int) netip.Addr {
	var a [4]byte
	copy(a[:], pkt[off:off+4])
	return netip.AddrFrom4(a)
}

// buildTCPSyn 造一个 40 字节的最小 TCP SYN（不带选项），校验和按真实算法算好。
func buildTCPSyn(src, dst [4]byte, sport, dport uint16) []byte {
	pkt := make([]byte, 40)
	pkt[0] = 0x45
	pkt[2], pkt[3] = 0, 40
	pkt[8] = 64
	pkt[9] = 6
	copy(pkt[12:16], src[:])
	copy(pkt[16:20], dst[:])
	pkt[20], pkt[21] = byte(sport>>8), byte(sport)
	pkt[22], pkt[23] = byte(dport>>8), byte(dport)
	pkt[32] = 5 << 4 // data offset = 5 words
	pkt[33] = 0x02   // SYN
	fixTCPChecksum(pkt[20:], src, dst)
	fixIPv4HeaderChecksum(pkt)
	return pkt
}

func ipv4HeaderChecksumOK(pkt []byte) bool {
	ihl := int(pkt[0]&0x0F) * 4
	if ihl < 20 || ihl > len(pkt) {
		return false
	}
	return fold16(onesSum(0, pkt[:ihl])) == 0xFFFF
}

func tcpChecksumOK(pkt []byte) bool {
	ihl := int(pkt[0]&0x0F) * 4
	total := int(pkt[2])<<8 | int(pkt[3])
	if ihl < 20 || total > len(pkt) || total <= ihl {
		return false
	}
	tcp := pkt[ihl:total]
	var sum uint32
	sum = onesSum(sum, pkt[12:16])
	sum = onesSum(sum, pkt[16:20])
	sum += uint32(pkt[9])
	sum += uint32(len(tcp))
	sum = onesSum(sum, tcp)
	return fold16(sum) == 0xFFFF
}
