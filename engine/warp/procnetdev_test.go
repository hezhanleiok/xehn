package warp

import (
	"testing"
)

// TestParseProcNetDevTakesOnlyTun 守住「只统计 tun」这条。
//
// 把 wlan0 / rmnet_data0 一起算进来会让「赛风上下行」把物理网卡流量也算上：
// 数字一直有、看起来在跑，但那是手机自己的网 —— 比显示 0 更容易骗人。
func TestParseProcNetDevTakesOnlyTun(t *testing.T) {
	// 真实 /proc/net/dev 的形态：两行表头 + 每网卡一行。
	content := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000000   5000    0    0    0     0          0         0  1000000   5000    0    0    0     0       0          0
 wlan0: 9000000  20000    0    0    0     0          0         0  3000000   8000    0    0    0     0       0          0
  tun0:   12345    100    0    0    0     0          0         0     6789     80    0    0    0     0       0          0
`
	rx, tx, ok := parseProcNetDev(content)
	if !ok {
		t.Fatal("有明显 tun0 数据时必须返回 ok")
	}
	if rx != 12345 {
		t.Fatalf("rx 应只来自 tun0 = 12345，得到 %d（是不是把 wlan0/lo 算进去了）", rx)
	}
	if tx != 6789 {
		t.Fatalf("tx 应只来自 tun0 = 6789，得到 %d", tx)
	}
}

// TestParseProcNetDevNoTun 没有 tun 网卡时必须返回 false，不能返回 0 当真值。
//
// 返回 ok=false 才是「这张表里有 tun 吗」的正确回答；否则调用方会把
// 「物理网卡 0 字节」当成「隧道 0 字节」。
func TestParseProcNetDevNoTun(t *testing.T) {
	content := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000   10    0    0    0     0          0         0  1000   10    0    0    0     0       0          0
 wlan0: 5000   20    0    0    0     0          0         0  2000   15    0    0    0     0       0          0
`
	if _, _, ok := parseProcNetDev(content); ok {
		t.Fatal("没有 tun 网卡时必须返回 false")
	}
}

// TestParseProcNetDevMultipleTun 多张 tun 时有几张算几张（累加）。
//
// 双 VPN 叠加 / 旧接口没回收时会出现 tun0 + tun1，两个都是隧道流量。
func TestParseProcNetDevMultipleTun(t *testing.T) {
	content := ` tun0:  1000  10  0 0 0 0 0 0  2000  20  0 0 0 0 0 0
 tun1:   500   5  0 0 0 0 0 0   300   3  0 0 0 0 0 0
 wlan0: 99999 99  0 0 0 0 0 0  8888  8  0 0 0 0 0 0
`
	rx, tx, ok := parseProcNetDev(content)
	if !ok {
		t.Fatal("两张 tun 必须返回 ok")
	}
	if rx != 1500 || tx != 2300 {
		t.Fatalf("应累加两张 tun：rx=1500 tx=2300，得到 rx=%d tx=%d", rx, tx)
	}
}

// TestParseProcNetDevMalformed 残缺/畸形行不能 panic，也不能污染结果。
func TestParseProcNetDevMalformed(t *testing.T) {
	cases := []string{
		"",
		"garbage",
		"tun0:\n",
		"tun0: notanumber 1 2 3 4 5 6 7 8 9",
		"tun0: 1 2 3", // 字段不够
	}
	for _, c := range cases {
		if _, _, ok := parseProcNetDev(c); ok {
			t.Fatalf("畸形输入 %q 不该返回 ok", c)
		}
	}
	// 混合：一行好一行坏，好那行必须算进来。
	mixed := "tun0: bad\n tun0: 111 1 0 0 0 0 0 0 222 1 0 0 0 0 0 0\n"
	rx, tx, ok := parseProcNetDev(mixed)
	if !ok || rx != 111 || tx != 222 {
		t.Fatalf("好行应被采纳：rx=111 tx=222，得到 rx=%d tx=%d ok=%v", rx, tx, ok)
	}
}

// TestAnyTunIfaceCountersFallsBackToProc 确认优先用 /proc/net/dev。
//
// 这条路径的意义：/sys/class/net 在部分 ROM 上被 SELinux 拦，如果只靠它，
// 「赛风上下行」在这些机器上会永远显示 0（就是本轮要修的那个 bug 的复现条件）。
// 这里不做环境断言（测试机可能真没有 tun），只保证函数在两种数据源都不存在时
// 安静地返回 false，而不是 panic 或返回假数字。
func TestAnyTunIfaceCountersFallsBackToProc(t *testing.T) {
	rx, tx, ok := anyTunIfaceCounters()
	if ok {
		t.Logf("本机读到了 tun 统计：rx=%d tx=%d（来源 /proc/net/dev 或 sysfs）", rx, tx)
		return
	}
	if rx != 0 || tx != 0 {
		t.Fatalf("ok=false 时不该带出数字，得到 rx=%d tx=%d", rx, tx)
	}
}
