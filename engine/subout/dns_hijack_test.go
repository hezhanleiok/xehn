package subout

// DNS 劫持与内核上游的关系（0.2.99）。
//
// 0.2.98 的真机「连上了但所有网页打不开」，根因是这两个列表**撞了**：
//
//	dns-hijack: any:53                      ← 把内核自己的上游查询也接住
//	nameserver: 1.1.1.1 / 8.8.8.8           ← 正是应用用的那两个地址
//
// 内核解析域名 → 自己的查询被自己的 fake-ip 中间件接住 → 拿到 198.19.x.x
// → L3 出口（openvpn）把假地址塞进隧道 → 所有域名请求超时。
//
// 这两个列表必须**互不相交**，而且 dns-hijack 不能写 any:53。
// 这里把它钉成不变量：以后有人为了「多覆盖几个 DNS」把 1.1.1.1 加回上游，
// 测试会立刻红。

import (
	"strings"
	"testing"
)

// TestResolverDNSMustNotCollideWithHijack 是这次根因的最小不变量。
func TestResolverDNSMustNotCollideWithHijack(t *testing.T) {
	if len(overseasResolverDNS) == 0 || len(hijackDNS) == 0 {
		t.Fatal("两个列表都不该为空")
	}
	for _, h := range hijackDNS {
		for _, r := range overseasResolverDNS {
			if h == r {
				t.Fatalf("内核上游 %s 同时是 dns-hijack 的目标：内核自己的查询会被"+
					"自己的 fake-ip 中间件接住，L3 出口拿到假地址（0.2.98 根因）", h)
			}
		}
	}
}

// TestDNSHijackOnlyAppServers 守渲染结果：
// hijack 只覆盖下发给应用的那两个地址，且不再是 any:53。
func TestDNSHijackOnlyAppServers(t *testing.T) {
	// TUNFD 只影响「要不要渲染 tun 段」，传 1 就能看到 dns-hijack 的写法
	// （BuildConfig 不校验 fd 本身）。
	yamlText, err := BuildConfig(Options{
		TUNFD:     1,
		MTU:       1280,
		MixedPort: freePort(),
		APIPort:   freePort(),
		DNSPort:   freePort(),
		Group:     "订阅出口",
		Proxies:   []map[string]any{{"name": "占位", "type": "direct"}},
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if strings.Contains(yamlText, "any:53") {
		t.Fatalf("dns-hijack 又写回 any:53 了：\n%s", yamlText)
	}
	for _, ip := range hijackDNS {
		if !strings.Contains(yamlText, ip+":53") {
			t.Fatalf("dns-hijack 里没有 %s:53：\n%s", ip, yamlText)
		}
	}
	// 上游必须是另外两个地址，而且不能出现在 hijack 里。
	for _, ip := range overseasResolverDNS {
		if !strings.Contains(yamlText, ip) {
			t.Fatalf("nameserver 里没有 %s：\n%s", ip, yamlText)
		}
	}
}

// TestMihomoAcceptsNarrowHijack 确认这个版本的 mihomo 接受 "ip:53" 形式的
// dns-hijack（写错格式是**解析期**失败，表现是内核根本起不来）。
func TestMihomoAcceptsNarrowHijack(t *testing.T) {
	yamlText := `
mixed-port: ` + itoa(freePort()) + `
mode: rule
log-level: silent
ipv6: false
tun:
  enable: false
  stack: gvisor
  dns-hijack:
    - 1.1.1.1:53
    - 8.8.8.8:53
dns:
  enable: true
  listen: 0.0.0.0:0
  enhanced-mode: fake-ip
  fake-ip-range: 198.19.0.1/16
  default-nameserver:
    - 223.5.5.5
  nameserver:
    - 8.8.4.4
    - 9.9.9.9
proxies:
  - name: 占位
    type: direct
rules:
  - MATCH,占位
`
	if err := Start(yamlText); err != nil {
		t.Fatalf("内核不接受这份 dns-hijack 写法: %v", err)
	}
	Stop()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
