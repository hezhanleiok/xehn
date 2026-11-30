package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 这个文件钉住 2026-11-30 真机三个问题的**结构性前提**。
//
// 它们全都是「判据条件写太宽 / 变量漏设」造成的，不是算法错：
//   1. 订阅模式 + OpenVPN：首页延迟从头到尾「测量中」；
//   2. 订阅模式 + 赛风：上下行 0、还自动重连了两次（Psiphon 自己报 32 MB）；
//   3. WARP 模式 + 赛风：上下行 0（延迟有）。
//
// 单测跑不出真机行为，但能把「哪条分支必须存在」钉死 —— 这类 bug 一旦
// 被人「顺手简化」掉，真机就会出现同样的症状。

// TestLatencyIsNotGatedByHostProbe 钉住问题 1 的根因。
//
// 0.2.94 之前 startStats 里整段延迟测量被 `if hostProbe && …` 包住。
// 出口模式下 hostProbe 恒为 false（进程被排除出 VPN），于是延迟一次都不测，
// 首页永远显示「测量中…」。
//
// 判据：延迟那一段**不能**依赖 hostProbe —— 订阅出口的延迟来自 mihomo 的
// /delay，出口模式的延迟来自出口自己的 SOCKS，两条都不走宿主栈。
func TestLatencyIsNotGatedByHostProbe(t *testing.T) {
	src := readEngineSource(t, "engine.go")

	// 定位「显示用延迟」那一段：它必须存在且不能带 hostProbe。
	const marker = "egressNow := e.subEgressKindNow()"
	idx := strings.Index(src, marker)
	if idx < 0 {
		t.Fatalf("没找到延迟显示段（%q）。如果这段被删了，订阅+OpenVPN 的延迟会一直"+
			"显示「测量中」（2026-11-30 真机问题 1）", marker)
	}
	// 取 marker 之后 2500 字符，检查这段里没有 hostProbe 参与条件
	tail := src[idx:]
	if len(tail) > 2500 {
		tail = tail[:2500]
	}
	// 允许出现 hostProbe（else 分支里正常隧道要用），但第一个 if/else 链
	// 的开头不能是 `if hostProbe`。
	firstIf := strings.Index(tail, "if ")
	if firstIf < 0 {
		t.Fatalf("延迟段里没有 if 分支，结构变了，请重新核对")
	}
	head := tail[:firstIf]
	if strings.Contains(head, "hostProbe") {
		t.Errorf("延迟显示段仍然被 hostProbe 挡住（%q）：出口模式下 hostProbe 恒为 false，"+
			"会把整段延迟测量跳过 —— 这正是「延迟一直测量中」的根因", head)
	}
}

// TestPsiphonRegistersEgressKind 钉住问题 3 的根因。
//
// WARP 模式走 connectPsiphon，它以前**没有**调用 setSubEgressKind。
// 于是 SubEgressKind() 返回 ""，所有「出口专属」的判断（数据面判死、
// 读数来源、延迟来源）全部被跳过 —— 真机表现就是「上下行没数据」。
func TestPsiphonRegistersEgressKind(t *testing.T) {
	src := readEngineSource(t, "warpbackend.go")

	// connectPsiphon 的返回处必须登记出口类型。
	idx := strings.Index(src, "func (b *warpBackend) connectPsiphon(")
	if idx < 0 {
		t.Fatalf("没找到 connectPsiphon")
	}
	end := strings.Index(src[idx:], "\n}\n")
	if end < 0 {
		t.Fatalf("connectPsiphon 函数体没找到结尾")
	}
	body := src[idx : idx+end]
	if !strings.Contains(body, `setSubEgressKind("psiphon")`) {
		t.Errorf("connectPsiphon 没有登记出口类型：SubEgressKind() 会返回空，" +
			"WARP 模式 + 赛风的上下行读数与数据面判死全部失效（2026-11-30 问题 3）")
	}
}

// TestPsiphonEnablesBytesNotice 钉住问题 2 的读数来源。
//
// 赛风的实时字节只能来自 tunnel-core 的 BytesTransferred notice
// （EmitBytesTransferred）。没有它，Counters() 只能读网卡统计 ——
// 而 Android 上 VPN 接口的 statistics 常不可读，于是恒 0 →
// 采样器判「30 秒零流量」→ 自动重连（真机：Psiphon 报 32 MB 却判死）。
func TestPsiphonEnablesBytesNotice(t *testing.T) {
	src := readEngineSource(t, filepath.Join("warp", "psiphon.go"))
	if !strings.Contains(src, `cfg["EmitBytesTransferred"] = true`) {
		t.Errorf("Psiphon 配置没有打开 EmitBytesTransferred：拿不到实时字节，" +
			"首页上下行恒 0 且会被「零流量」误判成出口已死")
	}
	if !strings.Contains(src, `case "BytesTransferred":`) {
		t.Errorf("handleNotice 没有解析 BytesTransferred：即使开了通知也用不上")
	}
}

// TestZeroFlowNeedsTrustworthyCounters 钉住问题 2 的判死护栏。
//
// 「零流量」只有在**读数可信**时才允许判死。读不到计数时宁可漏判，
// 也不能误杀一条正在工作的隧道。
func TestZeroFlowNeedsTrustworthyCounters(t *testing.T) {
	src := readEngineSource(t, "engine.go")
	if !strings.Contains(src, "countersTrustworthy()") {
		t.Errorf("「零流量判死」没有先检查计数器可信度：网卡统计读不到时会把" +
			"健康出口判死并重连（2026-11-30 订阅+赛风自动重连两次）")
	}
}

// readEngineSource 读引擎源文件（测试与源码同目录）。
func readEngineSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", name, err)
	}
	return string(b)
}
