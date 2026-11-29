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
// openvpnExit 内部的两个原子计数器按**物理读写方向**累加，含义与对外约定相反：
//
//	txBytes += 从 tun 读出  → 手机发往节点 = 上传
//	rxBytes += 写进 tun     → 节点发回手机 = 下载
//
// 所以 counters() 必须返回 (rxBytes, txBytes)，即「下载在前、上传在后」的字段顺序，
// 才能真正对上外部的 (tx=上传, rx=下载)。
//
// 这段代码历史上就是因为字段名与含义对不上，把上下行整个报反了：用户看到
// 「下载只有几十 KB、上传却几十兆」。本组用例把方向钉死，任何「顺手整理字段顺序」
// 的改动都会在这里失败。

// counters() 必须返回 (上传, 下载)，而字段的物理顺序是 (上传, 下载) 的反面。
func TestOpenVPNCountersReportUpDown(t *testing.T) {
	const upBytes, downBytes = uint64(1111), uint64(2222)

	e := &openvpnExit{}
	e.txBytes.Store(upBytes)   // 从 tun 读出 = 上传
	e.rxBytes.Store(downBytes) // 写进 tun   = 下载

	tx, rx := e.counters()
	if tx != upBytes {
		t.Fatalf("counters() 的 tx = %d，期望 %d（tx 必须是**上传**）："+
			"字段按物理方向累加，counters 出口处必须对调", tx, upBytes)
	}
	if rx != downBytes {
		t.Fatalf("counters() 的 rx = %d，期望 %d（rx 必须是**下载**）", rx, downBytes)
	}
}

// 只有下行时，界面上应该只看到 rx（下载），tx 必须为 0。
func TestOpenVPNCountersDownloadOnly(t *testing.T) {
	e := &openvpnExit{}
	e.rxBytes.Store(9000) // 只有「写进 tun」= 纯下载

	tx, rx := e.counters()
	if tx != 0 {
		t.Fatalf("纯下载场景下 tx = %d，必须是 0（否则首页会显示「上传 9 KB、下载 0」）", tx)
	}
	if rx != 9000 {
		t.Fatalf("纯下载场景下 rx = %d，期望 9000", rx)
	}
}

// 只有上行时同样要分清。
func TestOpenVPNCountersUploadOnly(t *testing.T) {
	e := &openvpnExit{}
	e.txBytes.Store(3000) // 只有「从 tun 读出」= 纯上传

	tx, rx := e.counters()
	if tx != 3000 {
		t.Fatalf("纯上传场景下 tx = %d，期望 3000", tx)
	}
	if rx != 0 {
		t.Fatalf("纯上传场景下 rx = %d，必须是 0", rx)
	}
}

// statLine 里「本机发包 / 节点回包」必须与 counters 的口径一致。
func TestOpenVPNStatLineUsesUpDown(t *testing.T) {
	e := &openvpnExit{}
	e.txBytes.Store(500)   // 上传
	e.rxBytes.Store(70000) // 下载

	line := e.statLine()
	if !strings.Contains(line, "本机发包 500 B") {
		t.Fatalf("statLine 的本机发包应为 500 B（上传），实际：%s", line)
	}
	if !strings.Contains(line, "节点回包 70000 B") {
		t.Fatalf("statLine 的节点回包应为 70000 B（下载），实际：%s", line)
	}
}

// 字段注释必须说清楚「哪个是上传、哪个是下载」。
//
// 这不是形式主义：这段代码历史上就是因为名字和含义对不上，才把上下行报反了。
// 用例扫源码，防止有人「顺手」把注释改回去。
func TestOpenVPNCounterFieldCommentsStayCorrect(t *testing.T) {
	data, err := os.ReadFile("openvpn.go")
	if err != nil {
		t.Fatalf("读不到 openvpn.go：%v", err)
	}
	src := string(data)
	for _, want := range []string{
		"从 tun 读出 = 手机上传",
		"写进 tun = 手机下载",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("openvpn.go 里缺了方向说明 %q —— "+
				"字段名与物理方向相反是这段代码最容易再次出错的地方", want)
		}
	}
}
