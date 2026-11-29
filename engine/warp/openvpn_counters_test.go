package warp

import (
	"os"
	"strings"
	"testing"
)

// 这一组用例锁住「首页上下行方向」这条约定。
//
// 对外约定（见 Session.Counters 文档、engine.dataCounters 与 tunstat.go）：
//
//	tx = 手机**上传**的字节（界面「↑」）
//	rx = 手机**下载**的字节（界面「↓」）
//
// openvpnExit 内部的两个原子计数器按**syscall 视图**累加，与对外约定正好相反：
//
//	e.file.Read  从 tun 读出 → 手机发的包  → 累加到 rxBytes = **上传**
//	e.file.Write 写进 tun     → 节点发的包  → 累加到 txBytes = **下载**
//
// 所以 counters() 必须返回 (rxBytes, txBytes)。
//
// ## 这段代码为什么值得单独写一段注释
//
// 起初字段名与含义对不上，上下行整个报反：用户看到「下载只有几十 KB、上传却
// 几十兆」。0.2.90 修过一次，但修法是**把字段注释改掉让注释与代码自洽** ——
// 代码本身是错的，注释一改，下面这组用例里「按注释给字段赋值」的写法就跟着错，
// 用例于是绿了，bug 原样留在真机上。
//
// 教训：断言必须站在**物理事实**上（谁是上传、谁是下载由 tun 的读写方向决定），
// 不能站在字段注释上。所以这里的每个赋值都先写清「这笔字节在物理上是什么」。

// 正常浏览网页：下载远大于上传。方向反了会显示成「上传几十兆、下载几兆」。
func TestOpenVPNCountersReportUpDown(t *testing.T) {
	const upBytes, downBytes = uint64(1111), uint64(2222)

	e := &openvpnExit{}
	// 物理事实：1111 B 是手机发出去的（从 tun 读出）→ 落在 rxBytes
	e.rxBytes.Store(upBytes)
	// 物理事实：2222 B 是节点发回来的（写进 tun）→ 落在 txBytes
	e.txBytes.Store(downBytes)

	tx, rx := e.counters()
	if tx != upBytes {
		t.Fatalf("counters() 的 tx = %d，期望 %d（tx 必须是**上传**）："+
			"字段按 syscall 视图累加，counters 出口处必须对调", tx, upBytes)
	}
	if rx != downBytes {
		t.Fatalf("counters() 的 rx = %d，期望 %d（rx 必须是**下载**）", rx, downBytes)
	}
}

// 纯下载（刷网页、看视频）：界面上只能看到 rx，tx 必须是 0。
func TestOpenVPNCountersDownloadOnly(t *testing.T) {
	e := &openvpnExit{}
	// 物理事实：「写进 tun」= 纯下载 → txBytes
	e.txBytes.Store(9000)

	tx, rx := e.counters()
	if tx != 0 {
		t.Fatalf("纯下载场景下 tx = %d，必须是 0（否则首页显示「上传 9 KB、下载 0」）", tx)
	}
	if rx != 9000 {
		t.Fatalf("纯下载场景下 rx = %d，期望 9000", rx)
	}
}

// 纯上传（发消息、POST）：只有 tx。
func TestOpenVPNCountersUploadOnly(t *testing.T) {
	e := &openvpnExit{}
	// 物理事实：「从 tun 读出」= 纯上传 → rxBytes
	e.rxBytes.Store(3000)

	tx, rx := e.counters()
	if tx != 3000 {
		t.Fatalf("纯上传场景下 tx = %d，期望 3000", tx)
	}
	if rx != 0 {
		t.Fatalf("纯上传场景下 rx = %d，必须是 0", rx)
	}
}

// statLine 是给人读的，必须和 counters 同口径：本机发包=上传，节点回包=下载。
func TestOpenVPNStatLineUsesUpDown(t *testing.T) {
	e := &openvpnExit{}
	e.rxBytes.Store(500)   // 上传
	e.txBytes.Store(70000) // 下载

	line := e.statLine()
	if !strings.Contains(line, "本机发包 500 B") {
		t.Fatalf("statLine 的本机发包应为 500 B（上传），实际：%s", line)
	}
	if !strings.Contains(line, "节点回包 70000 B") {
		t.Fatalf("statLine 的节点回包应为 70000 B（下载），实际：%s", line)
	}
}

// counters() 必须是对调返回的，不能按字段顺序返回。
//
// 这条是**结构断言**：上面三条用真实语义赋值，已经能抓住方向错误；
// 这一条额外钉住「实现里必须出现对调」这个形状，防止有人为了让别的用例
// 变绿又把累加点或返回顺序改回同义反复。
func TestOpenVPNCountersReturnSwapped(t *testing.T) {
	data, err := os.ReadFile("openvpn.go")
	if err != nil {
		t.Fatalf("读不到 openvpn.go：%v", err)
	}
	src := string(data)

	if !strings.Contains(src, "return e.rxBytes.Load(), e.txBytes.Load()") {
		t.Fatal("counters() 必须 return (rxBytes, txBytes) —— " +
			"txBytes 累加的是「写进 tun」=下载，按字段顺序返回会把上下行报反")
	}

	// 累加点也不能反过来：从 tun 读出加 rxBytes，写进 tun 加 txBytes。
	for _, want := range []string{
		// file.Read 之后
		"e.rxBytes.Add(uint64(n))",
		// file.Write 之后
		"e.txBytes.Add(uint64(len(pkt)))",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("openvpn.go 里找不到累加点 %q —— "+
				"从 tun 读出=上传(rxBytes)，写进 tun=下载(txBytes)", want)
		}
	}
}
