package warp

// SOCKS5 UDP ASSOCIATE（0.2.98）。
//
// 为什么必须有：WARP 模式 + OpenVPN 出口的前置是 warp-bridge（一个本地 SOCKS5）。
// 以前它只做 TCP CONNECT，于是**只有 tcp 传输的 OpenVPN 节点能经它拨出** ——
// VPN Gate 的节点绝大多数是 udp，真机日志里 22 个同国候选只剩「候选 1 个」，
// 而唯一那个 TCP 节点一旦拨不通，整次连接就 100% 失败（用户看到的就是
// 「刷新测速全正常、点连接必失败」）。
//
// 有了 UDP ASSOCIATE，udp 传输的节点也能经这条桥走：
//
//	mihomo openvpn 出站(udp) → socks5 UDP ASSOCIATE → 本地 UDP socket
//	                          → WARP netstack 的 UDP → 端点
//
// 只实现 RFC 1928 的「单跳、无分片」子集：FRAG 非 0 的包直接丢弃（OpenVPN
// 的 MTU 1220 远小于任何会触发分片的尺寸，真出现分片说明上游有问题）。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// socksUDPAssociate 是 RFC 1928 的 CMD 值。
const socksUDPAssociate = 3

// serveSocksUDP 处理一次 UDP ASSOCIATE。
//
// 生命周期按 RFC：**控制连接（那条 TCP）关闭就等于撤销关联**，所以这里
// 用一条 goroutine 读 c，读到 EOF 就 cancel 整个关联。
func serveSocksUDP(ctx context.Context, c net.Conn, path socksPath, rules *RuleSet) {
	if path.dialUDP == nil {
		// 这条会话没有 UDP 能力（fd 模式 / Psiphon 链）：明确拒绝，
		// 让 mihomo 回落到 TCP，而不是静默丢包。
		_ = socksReply(c, socksRefused)
		return
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = socksReply(c, socksRefused)
		return
	}
	defer pc.Close()
	// 回复 BND.ADDR/BND.PORT：客户端往这个地址发数据报。
	if err := socksReplyAddr(c, pc.LocalAddr().(*net.UDPAddr)); err != nil {
		return
	}

	udpCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// 控制连接上没有后续数据；读到 EOF/错误即撤销关联。
		_, _ = io.Copy(io.Discard, c)
		cancel()
		_ = pc.Close()
	}()

	var (
		mu     sync.Mutex
		ups    = make(map[string]net.Conn)
		client *net.UDPAddr
	)
	defer func() {
		mu.Lock()
		for _, u := range ups {
			_ = u.Close()
		}
		ups = nil
		mu.Unlock()
	}()

	buf := make([]byte, 64<<10)
	for {
		n, from, rerr := pc.ReadFromUDP(buf)
		if rerr != nil {
			return
		}
		target, payload, perr := parseSocksUDPDatagram(buf[:n])
		if perr != nil {
			continue
		}
		mu.Lock()
		client = from
		up, ok := ups[target]
		mu.Unlock()
		if !ok {
			host, _, _ := net.SplitHostPort(target)
			var ip netip.Addr
			if a, aerr := netip.ParseAddr(host); aerr == nil {
				ip = a
			}
			// 分流：与 TCP 那侧同一套判据。命中 direct 的（内网/自定义规则）
			// 不进隧道，用宿主 UDP 直接发。
			if rules.Decide(host, ip) == ActionDirect {
				conn, derr := net.Dial("udp", target)
				if derr != nil {
					continue
				}
				up = conn
			} else {
				conn, derr := path.dialUDP(udpCtx, "udp", target)
				if derr != nil {
					continue
				}
				up = conn
			}
			mu.Lock()
			ups[target] = up
			mu.Unlock()
			go udpReturn(udpCtx, pc, up, target, &mu, &client, ups)
		}
		_, _ = up.Write(payload)
	}
}

// udpReturn 把上游回包封成 SOCKS5 UDP 数据报发回客户端。
func udpReturn(
	ctx context.Context, pc *net.UDPConn, up net.Conn, target string,
	mu *sync.Mutex, client **net.UDPAddr, ups map[string]net.Conn,
) {
	defer func() {
		mu.Lock()
		if ups[target] == up {
			delete(ups, target)
		}
		mu.Unlock()
	}()
	buf := make([]byte, 64<<10)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := up.Read(buf)
		if n > 0 {
			if out := buildSocksUDPDatagram(target, buf[:n]); out != nil {
				mu.Lock()
				dst := *client
				mu.Unlock()
				if dst != nil {
					_, _ = pc.WriteToUDP(out, dst)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// parseSocksUDPDatagram 解析客户端发来的 UDP 数据报：
//
//	+----+------+------+----------+----------+----------+
//	|RSV | FRAG | ATYP | DST.ADDR | DST.PORT |   DATA   |
//	+----+------+------+----------+----------+----------+
func parseSocksUDPDatagram(b []byte) (target string, payload []byte, err error) {
	if len(b) < 4 {
		return "", nil, fmt.Errorf("udp 数据报太短（%d 字节）", len(b))
	}
	if b[2] != 0 {
		// 分片：不支持（见文件头说明）。
		return "", nil, fmt.Errorf("udp 分片 FRAG=%d 不支持", b[2])
	}
	atyp := b[3]
	var host string
	off := 4
	switch atyp {
	case socksIPv4:
		if len(b) < off+4+2 {
			return "", nil, fmt.Errorf("udp 数据报地址截断")
		}
		host = net.IP(b[off : off+4]).String()
		off += 4
	case socksIPv6:
		if len(b) < off+16+2 {
			return "", nil, fmt.Errorf("udp 数据报地址截断")
		}
		host = net.IP(b[off : off+16]).String()
		off += 16
	case socksDomain:
		if len(b) < off+1 {
			return "", nil, fmt.Errorf("udp 数据报域名截断")
		}
		l := int(b[off])
		off++
		if len(b) < off+l+2 {
			return "", nil, fmt.Errorf("udp 数据报域名截断")
		}
		host = string(b[off : off+l])
		off += l
	default:
		return "", nil, fmt.Errorf("udp 数据报地址类型 %d", atyp)
	}
	port := binary.BigEndian.Uint16(b[off : off+2])
	off += 2
	return net.JoinHostPort(host, fmt.Sprint(port)), b[off:], nil
}

// buildSocksUDPDatagram 把上游回包封成客户端期望的格式（源地址原样带回）。
func buildSocksUDPDatagram(target string, payload []byte) []byte {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil
	}
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	out := make([]byte, 0, len(payload)+22)
	out = append(out, 0, 0, 0) // RSV + FRAG
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			out = append(out, socksIPv4)
			out = append(out, ip4...)
		} else {
			out = append(out, socksIPv6)
			out = append(out, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return nil
		}
		out = append(out, socksDomain, byte(len(host)))
		out = append(out, host...)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	out = append(out, pb[:]...)
	return append(out, payload...)
}

// socksReplyAddr 回复一个具体的绑定地址（UDP ASSOCIATE 必须回真实端口，
// 客户端会把数据报发到它上面）。
func socksReplyAddr(c net.Conn, addr *net.UDPAddr) error {
	out := []byte{socksVersion, socksOK, 0}
	if ip4 := addr.IP.To4(); ip4 != nil {
		out = append(out, socksIPv4)
		out = append(out, ip4...)
	} else {
		out = append(out, socksIPv6)
		out = append(out, addr.IP.To16()...)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(addr.Port))
	_, err := c.Write(append(out, pb[:]...))
	return err
}

// dialUDPViaSOCKS5 通过支持 UDP ASSOCIATE 的本地 SOCKS5（mihomo socks-port / mixed-port）
// 建立针对目标地址 targetAddr 的单目标 UDP 连接，供订阅模式下探测 UDP 传输的 OpenVPN 节点使用。
func dialUDPViaSOCKS5(ctx context.Context, socksAddr, targetAddr string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	ctrl, err := d.DialContext(dctx, "tcp", socksAddr)
	if err != nil {
		return nil, err
	}
	closeCtrl := true
	defer func() {
		if closeCtrl {
			_ = ctrl.Close()
		}
	}()
	_ = ctrl.SetDeadline(time.Now().Add(timeout))

	if _, err := ctrl.Write([]byte{socksVersion, 1, socksNoAuth}); err != nil {
		return nil, err
	}
	var greet [2]byte
	if _, err := io.ReadFull(ctrl, greet[:]); err != nil {
		return nil, err
	}
	if greet[0] != socksVersion || greet[1] != socksNoAuth {
		return nil, fmt.Errorf("SOCKS5 认证协商失败: %v", greet)
	}

	req := []byte{socksVersion, socksUDPAssociate, 0, socksIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := ctrl.Write(req); err != nil {
		return nil, err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(ctrl, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[1] != socksOK {
		return nil, fmt.Errorf("订阅前置节点未开启 UDP 转发（SOCKS5 UDP ASSOCIATE rep=%d）", hdr[1])
	}

	var bndHost string
	switch hdr[3] {
	case socksIPv4:
		var b [4]byte
		if _, err := io.ReadFull(ctrl, b[:]); err != nil {
			return nil, err
		}
		bndHost = net.IP(b[:]).String()
	case socksIPv6:
		var b [16]byte
		if _, err := io.ReadFull(ctrl, b[:]); err != nil {
			return nil, err
		}
		bndHost = net.IP(b[:]).String()
	case socksDomain:
		var lb [1]byte
		if _, err := io.ReadFull(ctrl, lb[:]); err != nil {
			return nil, err
		}
		db := make([]byte, lb[0])
		if _, err := io.ReadFull(ctrl, db); err != nil {
			return nil, err
		}
		bndHost = string(db)
	default:
		return nil, fmt.Errorf("SOCKS5 UDP ASSOCIATE 未知地址类型: %d", hdr[3])
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(ctrl, portBuf[:]); err != nil {
		return nil, err
	}
	bndPort := int(binary.BigEndian.Uint16(portBuf[:]))
	if ip := net.ParseIP(bndHost); ip == nil || ip.IsUnspecified() {
		if sh, _, serr := net.SplitHostPort(socksAddr); serr == nil && sh != "" {
			bndHost = sh
		} else {
			bndHost = "127.0.0.1"
		}
	}
	relayAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(bndHost, fmt.Sprint(bndPort)))
	if err != nil {
		return nil, err
	}
	udpConn, err := net.DialUDP("udp", nil, relayAddr)
	if err != nil {
		return nil, err
	}
	_ = ctrl.SetDeadline(time.Time{})

	// 保活 TCP 控制连接：按 RFC 1928，控制连接读到 EOF 时关停 UDP。
	go func() {
		_, _ = io.Copy(io.Discard, ctrl)
		_ = udpConn.Close()
	}()
	closeCtrl = false
	return &socks5UDPClientConn{ctrl: ctrl, udp: udpConn, target: targetAddr}, nil
}

type socks5UDPClientConn struct {
	ctrl   net.Conn
	udp    *net.UDPConn
	target string
	once   sync.Once
}

func (c *socks5UDPClientConn) Read(p []byte) (int, error) {
	buf := make([]byte, 64<<10)
	for {
		n, err := c.udp.Read(buf)
		if err != nil {
			return 0, err
		}
		_, payload, perr := parseSocksUDPDatagram(buf[:n])
		if perr != nil {
			continue
		}
		if len(payload) > len(p) {
			return 0, errors.New("udp payload exceeds buffer")
		}
		copy(p, payload)
		return len(payload), nil
	}
}

func (c *socks5UDPClientConn) Write(p []byte) (int, error) {
	pkt := buildSocksUDPDatagram(c.target, p)
	if pkt == nil {
		return 0, fmt.Errorf("无效的目标地址: %q", c.target)
	}
	if _, err := c.udp.Write(pkt); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *socks5UDPClientConn) Close() error {
	var err error
	c.once.Do(func() {
		uerr := c.udp.Close()
		cerr := c.ctrl.Close()
		if uerr != nil {
			err = uerr
		} else {
			err = cerr
		}
	})
	return err
}

func (c *socks5UDPClientConn) LocalAddr() net.Addr              { return c.udp.LocalAddr() }
func (c *socks5UDPClientConn) RemoteAddr() net.Addr             { return c.udp.RemoteAddr() }
func (c *socks5UDPClientConn) SetDeadline(t time.Time) error      { return c.udp.SetDeadline(t) }
func (c *socks5UDPClientConn) SetReadDeadline(t time.Time) error  { return c.udp.SetReadDeadline(t) }
func (c *socks5UDPClientConn) SetWriteDeadline(t time.Time) error { return c.udp.SetWriteDeadline(t) }
