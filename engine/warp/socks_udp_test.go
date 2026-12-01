package warp

// UDP ASSOCIATE 的端到端护栏（0.2.98）。
//
// 为什么值得一条真跑回环的测试：这条能力是「WARP 模式 + OpenVPN 出口能不能
// 用 udp 节点」的唯一开关。它一旦坏了，表现是**所有 udp 节点都拨不出去**，
// 而日志里只会看到 mihomo 的 502 —— 与「节点质量差」完全分不开。
//
// 测试用本机 UDP echo 代替 netstack：要验的是 SOCKS5 这一层的
// 握手 / 地址解析 / 数据报封装 / 回包路径，不是 WARP 本身。

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// echoUDP 起一个回环 UDP echo，返回它的地址。
func echoUDP(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, rerr := pc.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

func TestSocksUDPAssociateRoundTrip(t *testing.T) {
	echo := echoUDP(t)

	// 桥：dialUDP 用宿主 UDP（等价于 netstack 的 UDP 拨号）。
	d := &net.Dialer{}
	path := socksPath{
		dial:     d.DialContext,
		dialUDP:  d.DialContext,
		inTunnel: false,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bridge listen: %v", err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go serveSOCKS(ctx, c, path, nil)
		}
	}()

	// 客户端：SOCKS5 UDP ASSOCIATE。
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := c.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("greeting: %v", err)
	}
	greet := make([]byte, 2)
	if _, err := io.ReadFull(c, greet); err != nil {
		t.Fatalf("greeting reply: %v", err)
	}
	if greet[0] != 0x05 || greet[1] != 0x00 {
		t.Fatalf("greeting reply = %v", greet)
	}
	// CMD=3（UDP ASSOCIATE），DST 全零。
	if _, err := c.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatalf("associate: %v", err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		t.Fatalf("associate reply head: %v", err)
	}
	if head[0] != 0x05 || head[1] != 0x00 {
		t.Fatalf("associate 被拒: %v", head)
	}
	var relayIP net.IP
	if head[3] == 0x01 {
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			t.Fatalf("bnd addr: %v", err)
		}
		relayIP = net.IP(b)
	} else {
		t.Fatalf("associate 回复的地址类型 = %d（只支持 v4 回环）", head[3])
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		t.Fatalf("bnd port: %v", err)
	}
	relay := &net.UDPAddr{IP: relayIP, Port: int(binary.BigEndian.Uint16(pb))}

	// 发一个数据报：RSV(2) FRAG(1) ATYP(1) ADDR(4) PORT(2) DATA
	payload := []byte("openvpn-over-udp")
	dg := []byte{0, 0, 0, 0x01}
	dg = append(dg, echo.IP.To4()...)
	var portb [2]byte
	binary.BigEndian.PutUint16(portb[:], uint16(echo.Port))
	dg = append(dg, portb[:]...)
	dg = append(dg, payload...)

	uc, err := net.DialUDP("udp", nil, relay)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer uc.Close()
	_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := uc.Write(dg); err != nil {
		t.Fatalf("send datagram: %v", err)
	}

	buf := make([]byte, 4096)
	n, err := uc.Read(buf)
	if err != nil {
		t.Fatalf("读回包失败（UDP 关联没打通）: %v", err)
	}
	got, gotPayload, perr := parseSocksUDPDatagram(buf[:n])
	if perr != nil {
		t.Fatalf("回包不是合法 SOCKS5 UDP 数据报: %v", perr)
	}
	if got != echo.String() {
		t.Fatalf("回包源地址 = %q，期望 %q", got, echo.String())
	}
	if string(gotPayload) != string(payload) {
		t.Fatalf("回包载荷 = %q，期望 %q", gotPayload, payload)
	}
}

func TestParseSocksUDPDatagramRejectsFragments(t *testing.T) {
	// FRAG != 0：不支持，必须丢弃（见 socks_udp.go 文件头）。
	_, _, err := parseSocksUDPDatagram([]byte{0, 0, 1, 0x01, 127, 0, 0, 1, 0, 80, 'x'})
	if err == nil {
		t.Fatal("分片数据报应该被拒绝")
	}
}
