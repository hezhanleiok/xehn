package subout

// fake-ip 与「内核自己的上游查询」的关系（0.2.99）。
//
// 这一条是那次「连上了但所有网页打不开」的**根因判定实验**，不是随手加的护栏。
//
// 现场（xhwarp-log-20261202-123307）：
//
//	[DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53
//	[TCP] dial 订阅出口 ... --> android.apis.google.com:443
//	      error: dial tcp 10.211.1.137:53761->198.19.0.10:443: context deadline exceeded
//
// 10.211.1.137 是隧道内的本机地址、198.19.0.10 是 fake-ip 池里的假地址 ——
// 等于「往 VPN 里发一个只在本机有意义的地址」。而预热用的是字面 IP
// （http://1.1.1.1/），所以日志上「已开始转发」和「全部超时」能同时成立。
//
// 一开始怀疑是「fake-ip 把假地址写进了共享缓存，L3 出站自己解析时又拿了回来」。
// 这个测试就是为了证实/证伪它：起一个 fake-ip 内核，客户端查询拿到假地址，
// 然后问**同一进程里的**内部解析器要同一个域名，看它回真地址还是假地址。
//
// 结论（本测试断言）：**回真地址**。也就是说 mihomo 的内部解析器是干净的，
// 假地址只能来自别处 —— 而唯一能让上游 DNS 返回 198.19.x.x 的，就是
// 内核自己的 `dns-hijack: any:53` 把它的查询接住了（见 config.go 的
// hijackDNS / overseasResolverDNS）。
//
// 这条断言必须留着：它同时证明「remote-dns-resolve 那条修法是错的」
// （给 L3 出站配 1.1.1.1 同样会被劫持），防止以后有人再走回头路。

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/resolver"
	"golang.org/x/net/dns/dnsmessage"
)

// realDNSAnswer 是本地上游对任何 A 查询回的「真实地址」。
var realDNSAnswer = [4]byte{203, 0, 113, 77}

// startFakeUpstream 起一个最小 DNS 上游：任何 A 查询都回 realDNSAnswer。
func startFakeUpstream(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("起 DNS 上游失败: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, rerr := pc.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			var req dnsmessage.Message
			if req.Unpack(buf[:n]) != nil || len(req.Questions) == 0 {
				continue
			}
			resp := dnsmessage.Message{
				Header: dnsmessage.Header{
					ID:                 req.Header.ID,
					Response:           true,
					RecursionDesired:   req.Header.RecursionDesired,
					RecursionAvailable: true,
				},
				Questions: req.Questions,
			}
			for _, q := range req.Questions {
				if q.Type == dnsmessage.TypeA {
					resp.Answers = append(resp.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{
							Name:  q.Name,
							Type:  dnsmessage.TypeA,
							Class: dnsmessage.ClassINET,
							TTL:   60,
						},
						Body: &dnsmessage.AResource{A: realDNSAnswer},
					})
				}
			}
			out, perr := resp.Pack()
			if perr != nil {
				continue
			}
			_, _ = pc.WriteToUDP(out, from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// queryDNS 向 127.0.0.1:port 发一次 A 查询，返回第一个地址。
func queryDNS(t *testing.T, port int, name string) net.IP {
	t.Helper()
	var q dnsmessage.Message
	q.Header.ID = 0x1234
	q.Header.RecursionDesired = true
	q.Questions = []dnsmessage.Question{{
		Name:  dnsmessage.MustNewName(name + "."),
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	}}
	raw, err := q.Pack()
	if err != nil {
		t.Fatalf("打包 DNS 查询失败: %v", err)
	}
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("连 DNS 端口失败: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(raw); err != nil {
		t.Fatalf("发 DNS 查询失败: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("读 DNS 响应失败: %v", err)
	}
	var resp dnsmessage.Message
	if err := resp.Unpack(buf[:n]); err != nil {
		t.Fatalf("解析 DNS 响应失败: %v", err)
	}
	for _, a := range resp.Answers {
		if ar, ok := a.Body.(*dnsmessage.AResource); ok {
			return net.IP(ar.A[:])
		}
	}
	return nil
}

func TestInternalResolverIgnoresFakeIP(t *testing.T) {
	const domain = "xehn-fakeip-probe.example"
	upstream := startFakeUpstream(t)
	dnsPort := freePort()
	// 手写配置：BuildConfig 在 TUNFD==0 时把 dns.listen 写成 0.0.0.0:0
	// （临时内核不对外提供 DNS），这里要一个真能查的端口。
	yamlText := fmt.Sprintf(`
mixed-port: %d
external-controller: 127.0.0.1:%d
mode: rule
log-level: silent
ipv6: false
dns:
  enable: true
  listen: 127.0.0.1:%d
  ipv6: false
  enhanced-mode: fake-ip
  fake-ip-range: 198.19.0.1/16
  default-nameserver:
    - 127.0.0.1:%d
  nameserver:
    - 127.0.0.1:%d
proxies:
  - name: 占位
    type: direct
proxy-groups:
  - name: 订阅出口
    type: select
    proxies:
      - 占位
rules:
  - MATCH,订阅出口
`, freePort(), freePort(), dnsPort, upstream, upstream)
	if err := Start(yamlText); err != nil {
		t.Fatalf("启动内核失败: %v", err)
	}
	defer Stop()

	var fake net.IP
	for i := 0; i < 20 && fake == nil; i++ {
		fake = queryDNS(t, dnsPort, domain)
		if fake == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if fake == nil {
		t.Skip("内核 DNS 没起来，跳过")
	}
	if !resolver.IsFakeIP(mustAddr(t, fake)) {
		t.Skipf("客户端拿到的是 %v（不是 fake-ip），本次环境没启用 fake-ip", fake)
	}
	host, found := resolver.FindHostByIP(mustAddr(t, fake))
	t.Logf("客户端拿到假地址 %v；FindHostByIP=%q(found=%v)；MappingEnabled=%v",
		fake, host, found, resolver.MappingEnabled())

	// 核心断言：内部解析器必须拿到真实地址。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ip, ierr := resolver.ResolveIP(ctx, domain)
	if ierr != nil {
		t.Fatalf("内部解析失败（本地上游应该是通的）: %v", ierr)
	}
	if ip.String() == fake.String() {
		t.Fatalf("内部解析器返回了假地址 %v —— 若真是这样，修法应该是 remote-dns-resolve；"+
			"但 0.2.99 的实测结论相反，说明结论变了，请重新定位", ip)
	}
	want := net.IP(realDNSAnswer[:]).String()
	if ip.String() != want {
		t.Fatalf("内部解析器返回 %v，期望上游给的 %v", ip, want)
	}
	t.Logf("内部解析器拿到真实地址 %v —— 假地址不是它产生的，"+
		"只能来自内核自己的 dns-hijack 接住了上游查询（见 config.go）", ip)
}

func mustAddr(t *testing.T, ip net.IP) netip.Addr {
	t.Helper()
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		t.Fatalf("地址无法转换: %v", ip)
	}
	return a.Unmap()
}
