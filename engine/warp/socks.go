package warp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	netstack "github.com/xhwarp/android-engine/warp/netstackx"
	"golang.org/x/net/proxy"
)

const (
	defaultSocksListen = "127.0.0.1"
	defaultSocksPort   = 1080
	socksTestingNote   = "For testing purposes ONLY."
)

// dialViaSOCKS 经一个本地 SOCKS5（订阅模式的 mihomo mixed-port）拨 TCP 地址。
// 失败时把「节点不通」的原始错误原样带回 —— 订阅节点掉线是最常见的失败，
// 包一层只会让用户看不出原因。
func dialViaSOCKS(ctx context.Context, socksAddr, addr string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	d, err := proxy.SOCKS5("tcp", socksAddr, nil, &net.Dialer{Timeout: timeout})
	if err != nil {
		return nil, err
	}
	if cd, ok := d.(proxy.ContextDialer); ok {
		dctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return cd.DialContext(dctx, "tcp", addr)
	}
	return d.Dial("tcp", addr)
}

func fetchExit(ctx context.Context, tn tunnel, timeout time.Duration) (metaResult, bool) {
	body, ok := tn.stack().fetch(ctx, timeout)
	if !ok {
		return metaResult{}, false
	}
	return parseMeta(body), true
}

// The warning comes before the address on purpose: the address is what gets
// copied, so the reader has to pass the caveat to reach it.

const (
	socksVersion  = 5
	socksNoAuth   = 0
	socksConnect  = 1
	socksOK       = 0
	socksRefused  = 5
	socksBadCmd   = 7
	socksIPv4     = 1
	socksDomain   = 3
	socksIPv6     = 4
	socksPortSize = 2
	// Not -timeout: that one bounds a handshake on a direct path, while this covers
	// the in-tunnel DNS lookup plus a TCP connect, both of which are slow through a
	// nested tunnel.
	socksDialTimeout = 10 * time.Second
)

// socksPath 描述「这个本地 SOCKS 把连接拨到哪里」。
//
// 三种会话各有一条路，必须分开，否则要么用不了、要么绕开出口：
//   - 仅代理 + WARP：隧道在 netstack 里，拨号必须走 netstack，域名也要在隧道内解析
//     （宿主解析会用到本机 DNS，既是泄露、又可能拿到本地不可用的 IP）；
//   - Psiphon：最终出口是 psiphon 自己，必须经它自己的本地 SOCKS 链式出去；
//   - 系统 VPN（fd 模式）：引擎进程不在 VPN 的例外列表里，普通 dial 会被系统路由
//     进 tun，也就是走这条隧道。**不能** protect 这些 socket，否则会绕开隧道。
type socksPath struct {
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// dialUDP 是 UDP ASSOCIATE 用的上游拨号；nil = 这条会话不支持 UDP，
	// 客户端来 ASSOCIATE 时直接拒绝（见 socks_udp.go）。
	dialUDP  func(ctx context.Context, network, addr string) (net.Conn, error)
	inTunnel bool
	tnet     *netstack.Net
	// hostResolveFirst 只给「订阅出口的内部桥」用：那条桥连的是**节点域名**，
	// 隧道 DNS 一旦超时（真机日志 `lookup github.com. on 1.1.1.1: no such host`），
	// 所有节点就都连不上、health check 全 65535。节点域名不算敏感信息，
	// 先宿主解析不构成泄露；解析失败再回退隧道 DNS。
	hostResolveFirst bool
}

func serveSOCKS(ctx context.Context, c net.Conn, path socksPath, rules *RuleSet) {
	defer c.Close()
	cmd, target, err := socksHandshake(c)
	if err != nil {
		return
	}
	if cmd == socksUDPAssociate {
		serveSocksUDP(ctx, c, path, rules)
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, socksDialTimeout)
	defer cancel()

	// 分流：命中 direct 的连接**不进隧道**，用本机的网络栈直接拨。
	//
	// 这里是整个 App 里唯一能按域名分流的地方：SOCKS5 请求带的是域名，
	// 而 VPN 模式只看得到 IP（见 docs/connection-modes-and-rules.md）。
	host, _, _ := net.SplitHostPort(target)
	var ip netip.Addr
	if a, perr := netip.ParseAddr(host); perr == nil {
		ip = a
	}
	if rules.Decide(host, ip) == ActionDirect {
		if dialDirect(dialCtx, c, target) {
			return
		}
		return
	}

	if path.inTunnel && path.tnet != nil {
		resolved := false
		if path.hostResolveFirst {
			if t2, herr := resolveOnHost(dialCtx, target); herr == nil {
				target, resolved = t2, true
			}
		}
		if !resolved {
			target, err = resolveInTunnel(dialCtx, path.tnet, target)
			if err != nil {
				socksReply(c, socksRefused)
				return
			}
		}
	}
	remote, err := path.dial(dialCtx, "tcp", target)
	if err != nil {
		socksReply(c, socksRefused)
		return
	}
	defer remote.Close()
	if err := socksReply(c, socksOK); err != nil {
		return
	}
	pipeBoth(c, remote)
}

// socks5DialFunc 把「另一个本地 SOCKS5」包装成拨号函数，用于链式出去。
//
// 目前只有 Psiphon 会话用它：它的出口藏在 tunnel-core 自己的 SOCKS 后面，
// 我们自己起的监听必须经它转发，否则会在 WARP 上游就落地（地区不对）。
func socks5DialFunc(addr string) (func(ctx context.Context, network, target string) (net.Conn, error), bool) {
	if addr == "" {
		return nil, false
	}
	d, err := proxy.SOCKS5("tcp", addr, nil, proxy.Direct)
	if err != nil {
		return nil, false
	}
	cd, ok := d.(proxy.ContextDialer)
	if !ok {
		return nil, false
	}
	return cd.DialContext, true
}

// pipeBoth 在两个连接之间双向转发。
//
// 不用裸 io.Copy：它是 32 KB 缓冲、而且完全不碰 TCP_NODELAY。Psiphon 的上游就是
// 走这个 SOCKS（一条 OSSH TCP 穿过去），32 KB 的小缓冲 + Nagle 会把高 RTT 链路上
// 的吞吐压得很低 —— 用户反馈「赛风能用但只有 2 Mbps」有这一份。
func pipeBoth(a, b net.Conn) {
	if ta, ok := a.(interface{ SetNoDelay(bool) error }); ok {
		_ = ta.SetNoDelay(true)
	}
	if tb, ok := b.(interface{ SetNoDelay(bool) error }); ok {
		_ = tb.SetNoDelay(true)
	}
	go copyStream(b, a)
	copyStream(a, b)
}

var socksCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256<<10)
		return &b
	},
}

func copyStream(dst, src net.Conn) {
	bp := socksCopyBufPool.Get().(*[]byte)
	defer socksCopyBufPool.Put(bp)
	_, _ = io.CopyBuffer(dst, src, *bp)
}

// dialDirect 用本机网络（不进隧道）连目标并把两条连接对接起来。
// 返回 true 表示已经处理完（调用方直接 return）；false 表示应该回 SOCKS 失败。
func dialDirect(ctx context.Context, c net.Conn, target string) bool {
	d := &net.Dialer{}
	remote, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		socksReply(c, socksRefused)
		return true
	}
	defer remote.Close()
	if err := socksReply(c, socksOK); err != nil {
		return true
	}
	pipeBoth(c, remote)
	return true
}

// Resolved inside the tunnel, never on the host: a host lookup would leak the
// query onto the very network this command exists to bypass, and it answers with
// addresses picked for the host's own region. The v4 answer is taken for the same
// reason the meta fetch takes it - and, nested, because netstack tries the
// addresses in order with a share of the deadline each, so an IPv6 answer that
// does not pass eats the budget the working v4 one needed.
// resolveOnHost 用宿主解析器解析目标（只给订阅出口的内部桥用）。
func resolveOnHost(ctx context.Context, target string) (string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); ip != nil {
		return target, nil
	}
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil || len(ips) == 0 {
		return "", errors.New("宿主解析失败")
	}
	return net.JoinHostPort(ips[0], port), nil
}

func resolveInTunnel(ctx context.Context, tnet *netstack.Net, target string) (string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return target, nil
	}
	ips, err := tnet.LookupContextHost(ctx, host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("no address for %s", host)
	}
	return net.JoinHostPort(preferV4(ips), port), nil
}

// socksHandshake 读掉握手，返回命令与目标地址。
//
// 0.2.98 起同时接受 CONNECT 与 UDP ASSOCIATE：WARP 模式 + OpenVPN 出口的
// 节点绝大多数是 udp 传输，只支持 CONNECT 等于把它们全挡在门外
// （见 socks_udp.go 的文件头）。
func socksHandshake(rw io.ReadWriter) (cmd byte, target string, err error) {
	head := make([]byte, 2)
	if _, err = io.ReadFull(rw, head); err != nil {
		return 0, "", err
	}
	if head[0] != socksVersion {
		return 0, "", fmt.Errorf("socks version %d", head[0])
	}
	if _, err = io.ReadFull(rw, make([]byte, head[1])); err != nil {
		return 0, "", err
	}
	if _, err = rw.Write([]byte{socksVersion, socksNoAuth}); err != nil {
		return 0, "", err
	}

	req := make([]byte, 4)
	if _, err = io.ReadFull(rw, req); err != nil {
		return 0, "", err
	}
	if req[0] != socksVersion {
		return 0, "", fmt.Errorf("socks version %d", req[0])
	}
	cmd = req[1]
	if cmd != socksConnect && cmd != socksUDPAssociate {
		_ = socksReply(rw, socksBadCmd)
		return 0, "", fmt.Errorf("socks command %d is not supported", cmd)
	}

	host, aerr := socksAddr(rw, req[3])
	if aerr != nil {
		return 0, "", aerr
	}
	port := make([]byte, socksPortSize)
	if _, err = io.ReadFull(rw, port); err != nil {
		return 0, "", err
	}
	return cmd, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))), nil
}

func socksAddr(r io.Reader, atyp byte) (string, error) {
	n := 0
	switch atyp {
	case socksIPv4:
		n = 4
	case socksIPv6:
		n = 16
	case socksDomain:
		size := make([]byte, 1)
		if _, err := io.ReadFull(r, size); err != nil {
			return "", err
		}
		n = int(size[0])
	default:
		return "", fmt.Errorf("socks address type %d", atyp)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	if atyp == socksDomain {
		return string(buf), nil
	}
	addr, ok := netip.AddrFromSlice(buf)
	if !ok {
		return "", fmt.Errorf("socks address of %d bytes", n)
	}
	return addr.String(), nil
}

// The bound address is what the client is told, and no client of a CONNECT-only
// proxy reads it, so the all-zero IPv4 placeholder stands in for it.
func socksReply(w io.Writer, rep byte) error {
	_, err := w.Write([]byte{socksVersion, rep, 0, socksIPv4, 0, 0, 0, 0, 0, 0})
	return err
}
