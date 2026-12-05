package warp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/amnezia-vpn/amneziawg-go/conn"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// deviceBatchSize 控制 UDP 批量收发上限（recvmmsg / sendmmsg）。
// 不直接用 wireguard-go 默认的 128：在扫描几十个端点时每个包分配 MaxMessageSize
// 缓冲会把安卓堆撑大（见 tunnel.go 说明）；取适中的 16，既能把包突发时的系统调用
// 次数压低一个数量级（明显降低高吞吐 CPU/调度开销），又把单实例批缓冲压在 ~32 KB。
const deviceBatchSize = 16

type batchPacketConn interface {
	ReadBatch(ms []ipv6.Message, flags int) (int, error)
	WriteBatch(ms []ipv6.Message, flags int) (int, error)
}

// SO_BINDTODEVICE rather than a source-IP bind, which cannot route traffic into
// a tun.
type deviceBind struct {
	iface    string
	mu       sync.RWMutex
	conn4    *net.UDPConn
	conn6    *net.UDPConn
	pc4      batchPacketConn
	pc6      batchPacketConn
	msgsPool sync.Pool
}

type sourceEndpoint struct{ dst netip.AddrPort }

func newDeviceBind(iface string) *deviceBind {
	return &deviceBind{
		iface: iface,
		msgsPool: sync.Pool{
			New: func() any {
				msgs := make([]ipv6.Message, deviceBatchSize)
				for i := range msgs {
					msgs[i].Buffers = make([][]byte, 1)
				}
				return &msgs
			},
		},
	}
}

func (b *deviceBind) getMessages() *[]ipv6.Message {
	return b.msgsPool.Get().(*[]ipv6.Message)
}

func (b *deviceBind) putMessages(msgs *[]ipv6.Message) {
	for i := range *msgs {
		(*msgs)[i].Buffers[0] = nil
		(*msgs)[i].Addr = nil
		(*msgs)[i].N = 0
		(*msgs)[i].NN = 0
		(*msgs)[i].Flags = 0
		if (*msgs)[i].OOB != nil {
			(*msgs)[i].OOB = (*msgs)[i].OOB[:0]
		}
	}
	b.msgsPool.Put(msgs)
}

func (b *deviceBind) listenSocket(network, addr string) (*net.UDPConn, error) {
	var lc net.ListenConfig
	// Two hooks on the same socket, and both have to run at creation time:
	// deviceControl pins it to an interface (desktop -I), protectControl keeps
	// the Android system VPN from swallowing the tunnel's own transport.
	lc.Control = func(netw, address string, c syscall.RawConn) error {
		if b.iface != "" {
			if err := deviceControl(b.iface, 0)(netw, address, c); err != nil {
				return err
			}
		}
		return protectControl(c)
	}
	pc, err := lc.ListenPacket(context.Background(), network, addr)
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

func (b *deviceBind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeLocked()

	var (
		c4     *net.UDPConn
		c6     *net.UDPConn
		actual int
	)
	for try := 0; try < 16; try++ {
		pStr := strconv.Itoa(int(port))
		var err error
		c4, err = b.listenSocket("udp4", net.JoinHostPort("0.0.0.0", pStr))
		if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) {
			return nil, 0, err
		}
		if c4 != nil {
			actual = c4.LocalAddr().(*net.UDPAddr).Port
		} else {
			actual = int(port)
		}
		c6, err = b.listenSocket("udp6", net.JoinHostPort("::", strconv.Itoa(actual)))
		if err != nil {
			if port == 0 && errors.Is(err, syscall.EADDRINUSE) && c4 != nil {
				_ = c4.Close()
				c4 = nil
				continue
			}
			// 若系统不支持 IPv6 或仅 v4 可用，允许纯 udp4 继续工作；只有在两条都起不来时报错。
			if c4 == nil {
				return nil, 0, err
			}
			c6 = nil
		}
		if c6 != nil && actual == 0 {
			actual = c6.LocalAddr().(*net.UDPAddr).Port
		}
		break
	}
	if c4 == nil && c6 == nil {
		return nil, 0, syscall.EAFNOSUPPORT
	}

	var fns []conn.ReceiveFunc
	diagLogged := false
	useBatch := runtime.GOOS == "linux" || runtime.GOOS == "android"
	if c4 != nil {
		rcvKB, sndKB := tuneUDPBuffers(c4)
		bindDiag.Store(fmt.Sprintf("隧道 UDP socket 缓冲 rcv=%dKB snd=%dKB", rcvKB, sndKB))
		diagLogged = true
		b.conn4 = c4
		var pc4 batchPacketConn
		if useBatch {
			pc4 = ipv4.NewPacketConn(c4)
			b.pc4 = pc4
		}
		fns = append(fns, b.makeReceive(pc4, c4))
	}
	if c6 != nil {
		rcvKB, sndKB := tuneUDPBuffers(c6)
		if !diagLogged {
			bindDiag.Store(fmt.Sprintf("隧道 UDP socket 缓冲 rcv=%dKB snd=%dKB", rcvKB, sndKB))
		}
		b.conn6 = c6
		var pc6 batchPacketConn
		if useBatch {
			pc6 = ipv6.NewPacketConn(c6)
			b.pc6 = pc6
		}
		fns = append(fns, b.makeReceive(pc6, c6))
	}
	return fns, uint16(actual), nil
}

// tuneUDPBuffers 把隧道 UDP socket 的内核收发缓冲拉大。
//
// 这是 WG/AWG 下行吞吐最便宜的一处提升：Android 给 UDP socket 的默认 rmem 只有
// 200 KB 量级，而这条 socket 要同时装「下行的全部密文包」。手机基带突发下行
// （几百 Mbps 的瞬时 burst）几百毫秒就能把它填满，之后内核直接丢包 —— 丢了就是
// wireguard-go 看到的重传，走的是 TCP 拥塞退避，用户看到的是「速度上不去、还抖」。
// 缓冲设大以后同一段突发能先存住再慢慢处理。
//
// 拿不到更大值时不报错：非 root 最多只能到 net.core.rmem_max，按系统上限跑即可。
func tuneUDPBuffers(c *net.UDPConn) (rcvKB, sndKB int) {
	const want = 8 << 20
	for _, sz := range []int{want, 4 << 20, 1 << 20, 512 << 10, 256 << 10} {
		if err := c.SetReadBuffer(sz); err == nil {
			rcvKB = sz / 1024
			break
		}
	}
	// 发送侧不需要那么大（上行突发小得多），但 4 MB 足够吸收积压。
	//
	// 多给两档小值（512K / 256K）：Android 的 net.core.wmem_max 常常只有
	// 1 MB 上下，原来只试 4M/1M，两个都失败就一个字节都没设上 —— 而
	// UDP 发送缓冲太小正是「上行被压在几兆」的典型原因（100 Mbps × 250ms
	// RTT 要在途 3 MB）。设不上时 rcvKB/sndKB 会是 0，日志里能直接看出来。
	for _, sz := range []int{4 << 20, 1 << 20, 512 << 10, 256 << 10} {
		if err := c.SetWriteBuffer(sz); err == nil {
			sndKB = sz / 1024
			break
		}
	}
	return rcvKB, sndKB
}

// bindDiag 记录最近一次隧道 UDP socket 的实际缓冲（KB）。
//
// 它只服务排查：真机上「下行 700 兆、上行几兆」如果伴随 snd 很小，
// 就说明发送缓冲没设上，而不是加密或 netstack 慢。
var bindDiag atomic.Value // string

// BindDiagNote 返回最近一次隧道 UDP socket 的缓冲摘要（没有就是空串）。
func BindDiagNote() string {
	if v, ok := bindDiag.Load().(string); ok {
		return v
	}
	return ""
}

func (b *deviceBind) makeReceive(pc batchPacketConn, c *net.UDPConn) conn.ReceiveFunc {
	return func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		if pc != nil && len(bufs) > 0 {
			msgs := b.getMessages()
			defer b.putMessages(msgs)
			limit := len(bufs)
			if limit > len(*msgs) {
				limit = len(*msgs)
			}
			for i := 0; i < limit; i++ {
				(*msgs)[i].Buffers[0] = bufs[i]
			}
			n, err := pc.ReadBatch((*msgs)[:limit], 0)
			if err != nil {
				// The only expected read error is the socket being closed; treat any as terminal
				// so the device's receive goroutine exits cleanly, as the Bind contract requires.
				return 0, net.ErrClosed
			}
			for i := 0; i < n; i++ {
				msg := &(*msgs)[i]
				if ua, ok := msg.Addr.(*net.UDPAddr); ok && ua != nil {
					sizes[i] = msg.N
					ap := ua.AddrPort()
					eps[i] = &sourceEndpoint{dst: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())}
				} else {
					sizes[i] = 0
				}
			}
			return n, nil
		}
		n, addr, err := c.ReadFromUDPAddrPort(bufs[0])
		if err != nil {
			return 0, net.ErrClosed
		}
		sizes[0] = n
		eps[0] = &sourceEndpoint{dst: netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())}
		return 1, nil
	}
}

func (b *deviceBind) Send(bufs [][]byte, ep conn.Endpoint) error {
	if len(bufs) == 0 {
		return nil
	}
	dst := ep.(*sourceEndpoint).dst
	addr := dst.Addr().Unmap()
	is6 := addr.Is6()

	b.mu.RLock()
	c := b.conn4
	pc := b.pc4
	if is6 {
		c = b.conn6
		pc = b.pc6
	}
	b.mu.RUnlock()

	if c == nil {
		return syscall.EAFNOSUPPORT
	}
	if pc != nil && len(bufs) > 1 {
		msgs := b.getMessages()
		defer b.putMessages(msgs)
		ua := &net.UDPAddr{Port: int(dst.Port())}
		if is6 {
			as16 := addr.As16()
			ua.IP = as16[:]
		} else {
			as4 := addr.As4()
			ua.IP = as4[:]
		}
		for start := 0; start < len(bufs); {
			chunk := len(bufs) - start
			if chunk > len(*msgs) {
				chunk = len(*msgs)
			}
			for i := 0; i < chunk; i++ {
				(*msgs)[i].Buffers[0] = bufs[start+i]
				(*msgs)[i].Addr = ua
			}
			sent := 0
			for sent < chunk {
				n, err := pc.WriteBatch((*msgs)[sent:chunk], 0)
				if err != nil {
					return err
				}
				if n == 0 {
					return errors.New("short UDP WriteBatch")
				}
				sent += n
			}
			start += chunk
		}
		return nil
	}
	ap := netip.AddrPortFrom(addr, dst.Port())
	for _, buf := range bufs {
		if _, err := c.WriteToUDPAddrPort(buf, ap); err != nil {
			return err
		}
	}
	return nil
}

func (b *deviceBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	addr, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return &sourceEndpoint{dst: netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())}, nil
}

func (b *deviceBind) closeLocked() error {
	var err error
	if b.conn4 != nil {
		if cerr := b.conn4.Close(); cerr != nil && err == nil {
			err = cerr
		}
		b.conn4 = nil
		b.pc4 = nil
	}
	if b.conn6 != nil {
		if cerr := b.conn6.Close(); cerr != nil && err == nil {
			err = cerr
		}
		b.conn6 = nil
		b.pc6 = nil
	}
	return err
}

func (b *deviceBind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeLocked()
}

func (b *deviceBind) SetMark(uint32) error { return nil }

func (b *deviceBind) BatchSize() int {
	if runtime.GOOS == "linux" || runtime.GOOS == "android" {
		return deviceBatchSize
	}
	return 1
}

func (e *sourceEndpoint) ClearSrc()           {}
func (e *sourceEndpoint) SrcToString() string { return "" }
func (e *sourceEndpoint) DstToString() string { return e.dst.String() }
func (e *sourceEndpoint) DstToBytes() []byte  { b, _ := e.dst.MarshalBinary(); return b }
func (e *sourceEndpoint) DstIP() netip.Addr   { return e.dst.Addr() }
func (e *sourceEndpoint) SrcIP() netip.Addr   { return netip.Addr{} }
