package warp

// WARP-in-WARP 的 MTU 账（0.2.101）。
//
// 真机（xhwarp-log-20261202-172949）：wwarp 外层 wg 已上线（数据面验过），
// 内层 13 个端点**全部**「握手成功、数据面不通」。同一条链路在桌面 netstack
// 模式下实测能通（10.7s 连上、出口 104.28.245.204），差别只有 fd 模式那一段。
//
// 结论：内层要再套一层封装（nestedOverhead），而外层 netstack 的 MTU 就是
// tunMTU —— 内层密文包一旦超过它就被整包丢掉。握手包 ~150 字节能过，
// TLS 证书包是满尺寸，全丢 → 表现成「数据面不通」。

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

func TestTunnelMTUFor(t *testing.T) {
	cases := []struct {
		name   string
		nested bool
		tunMTU int
		want   int
	}{
		{"普通隧道用默认值", false, 0, tunnelMTU},
		{"普通隧道用设置值", false, 1300, 1300},
		{"嵌套：默认 1280 减封装", true, 0, tunnelMTU - nestedOverhead},
		{"嵌套：设置值 1280 减封装", true, 1280, 1200},
		{"嵌套：设置值 1400 减封装", true, 1400, 1320},
	}
	for _, c := range cases {
		if got := tunnelMTUFor(c.nested, c.tunMTU); got != c.want {
			t.Errorf("%s: tunnelMTUFor(%v, %d) = %d，期望 %d",
				c.name, c.nested, c.tunMTU, got, c.want)
		}
	}
}

// TestNestedMTUFitsOuter 守的是这次根因本身：**满尺寸的内层 IP 包**封装之后
// 不能超过外层 MTU，否则整包被丢。
//
// 必须按真实账算，不能只比「内层 + nestedOverhead」：
//
//	WG 载荷补齐到 16 的倍数（最多 +15），再加 16 头 + 16 标签，外面再套
//	20 外层 IP + 8 外层 UDP。
//
// 真机就是这么栽的：内层 1220 补到 1232，+32 头标签 = 1264，+28 = 1292 > 1280。
func TestNestedMTUFitsOuter(t *testing.T) {
	const (
		wgHeaderTag = 32 // 16 头 + 16 Poly1305
		outerIPUDP  = 28 // 20 IP + 8 UDP
	)
	pad16 := func(n int) int { return (n + 15) &^ 15 }
	for _, outer := range []int{1280, 1400, 1500} {
		inner := tunnelMTUFor(true, outer)
		if inner <= 0 {
			t.Fatalf("外层 %d 算出的内层 MTU 是 %d", outer, inner)
		}
		wire := pad16(inner) + wgHeaderTag + outerIPUDP
		if wire > outer {
			t.Fatalf("外层 %d：内层 %d 补到 %d + %d = %d 超过外层，满尺寸包会被丢",
				outer, inner, pad16(inner), wgHeaderTag+outerIPUDP, wire)
		}
		t.Logf("外层 %d：内层 %d，封装后 %d（余量 %d）", outer, inner, wire, outer-wire)
	}
}

// TestKotlinNestedOverheadMatchesEngine 守跨语言常量：
// Kotlin 建 tun 时用 `s.mtu - WWARP_NESTED_OVERHEAD`，引擎用 `tunMTU - nestedOverhead`。
// 两边不一致 = 接口按一个值收、设备按另一个值封装，超过的那个整包丢。
func TestKotlinNestedOverheadMatchesEngine(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "app", "src", "main", "java",
		"com", "xiaohe", "vpn", "WarpVpnService.kt"))
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	re := regexp.MustCompile(`WWARP_NESTED_OVERHEAD\s*=\s*(\d+)`)
	m := re.FindSubmatch(b)
	if m == nil {
		t.Fatal("WarpVpnService.kt 里找不到 WWARP_NESTED_OVERHEAD")
	}
	got, _ := strconv.Atoi(string(m[1]))
	if got != nestedOverhead {
		t.Fatalf("Kotlin 的 WWARP_NESTED_OVERHEAD=%d，引擎的 nestedOverhead=%d —— 必须一致",
			got, nestedOverhead)
	}
}
