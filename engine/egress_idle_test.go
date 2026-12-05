package engine

import (
	"os"
	"strings"
	"testing"
)

// 这一组用例锁住「出口模式必须有一条不依赖宿主探针的健康判据」。
//
// 根因（2026-11-29 真机，订阅模式 + OpenVPN 出口）：
//
//	[engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）：延迟探测不参与健康判断，只用隧道流量
//	…（然后就是连上即断，日志里再无任何健康判定）
//
// engine.startStats 里健康判定整段被 `if hostProbe && …` 包住。订阅模式为了
// 让 mihomo 直连节点，会把自身包名排除出 VPN，于是 HostStackProbeInTunnel()
// 为假 → hostProbe=false → **探活一次都不跑**。出口模式下这就是「完全没有
// 健康判定」，只剩数据面失败回执一条（而它依赖泵自己报错）。
//
// 修法：出口模式（SubEgressKind != ""）额外加一条「长时间零流量」兜底。
// 这两条断言防止它被后人删掉或改成会被纯节点模式误伤的形式。

// 出口模式零流量兜底必须存在，并且带 30s 阈值。
func TestEgressIdleFallbackExists(t *testing.T) {
	data, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读不到 engine.go：%v", err)
	}
	src := string(data)

	if !strings.Contains(src, "egressIdleLimit") {
		t.Fatal("找不到出口模式的零流量兜底阈值 egressIdleLimit：" +
			"出口模式下 hostProbe 恒为 false，健康判定整段被跳过，必须有这条兜底")
	}
	if !strings.Contains(src, "egressIdleLimit = 90 * time.Second") {
		t.Fatal("egressIdleLimit 不是 90s。太短会把「挂着不动、只走保活」的健康隧道判死" +
			"（真机 23:10：连上后用户还没打开网页，30s 就自动重连）；太长则用户要等很久才自动恢复")
	}
	// 判据必须真的会走到 markNeedsRecover，否则只是记了个时间。
	if !strings.Contains(src, "判定出口数据面已死") {
		t.Fatal("找不到出口零流量判死的日志：兜底逻辑接上了但没有触发重连")
	}
}

// 兜底只能对「叠加出口」生效，不能误伤纯节点订阅模式。
//
// 纯节点模式下 hostProbe 同样可能为 false，但那条链路有 mihomo 自己的健康检查
// 和 rankSubExit 兜着。拿零流量去判死一条正常空闲的纯节点会话是明确的误伤。
func TestEgressIdleFallbackOnlyForOverlay(t *testing.T) {
	data, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读不到 engine.go：%v", err)
	}
	src := string(data)

	// 找到兜底判断那一段，确认它带了出口类型判据。
	const marker = "} else if egressKind != \"\" && now.Sub(noFlowSince) >= egressIdleLimit {"
	if !strings.Contains(src, marker) {
		t.Fatal("出口零流量兜底没有带上 `egressKind != \"\"` 判据：" +
			"纯节点订阅模式下 hostProbe 也可能为 false，会被这条误判成死链并强行重连")
	}
}

// 必须先按 flowed 重置计时，再判断是否超时。
//
// 顺序反了会在「刚好这一轮有流量」时仍然拿旧的计时戳判死 —— 现场表现是
// 「明明在下载，却被判成零流量并重连」。
func TestEgressIdleResetsBeforeJudging(t *testing.T) {
	data, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读不到 engine.go：%v", err)
	}
	src := string(data)

	resetIdx := strings.Index(src, "有字节在走就重置计时")
	judgeIdx := strings.Index(src, "} else if egressKind != \"\" && now.Sub(noFlowSince) >= egressIdleLimit {")
	if resetIdx < 0 {
		t.Fatal("找不到「有流量就重置计时」那一段")
	}
	if judgeIdx < 0 {
		t.Fatal("找不到零流量判定")
	}
	if resetIdx > judgeIdx {
		t.Fatal("「重置计时」写在了「判定超时」之后：同一轮里刚好有流量也会被旧计时判死")
	}
}

// 「读数可信」不等于「零流量等于死亡」—— 赛风的载荷计数在空闲时天然为 0。
//
// 0.2.97 修的是第二个成因，和 countersTrustworthy 那条**不是一回事**：
//
//	countersTrustworthy  → 这个数字准不准？（读不到时它恒为 0，是假的 0）
//	egressIdleVerdictUsable → 数字准，但它为 0 是否说明出口死了？
//
// 赛风的 BytesTransferred 只数 packet tunnel 的**载荷**（tunnel-core 的
// recentBytesSent/Swap），SSH/OSSH 保活走隧道自己的控制通道，一个载荷字节都不产生。
// 用户挂着不动三十秒 → 载荷恒 0 → 旧代码判「保活也没有回包」→ 自动重连一次。
// 用户 2026-12-01 报的「订阅模式，赛风出口出现一次自动断开重连」就是它。
func TestEgressIdleNeedsVerdictGate(t *testing.T) {
	data, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读不到 engine.go：%v", err)
	}
	src := string(data)

	if !strings.Contains(src, "egressIdleVerdictUsable()") {
		t.Fatal("找不到 egressIdleVerdictUsable：赛风的载荷计数在空闲时恒 0，" +
			"拿它判死会让「挂着不动」变成「自动重连」")
	}
	// 门闩必须真的接在判死分支上：只定义不调用等于没修。
	if !strings.Contains(src, "} else if !e.egressIdleVerdictUsable() {") {
		t.Fatal("egressIdleVerdictUsable 没有被接进「零流量判死」分支")
	}

	// 赛风必须豁免：它的计数口径是载荷，不含保活。
	if !strings.Contains(src, `case "psiphon":
		return false`) {
		t.Fatal("赛风没有被豁免「零流量判死」：它的保活不进 BytesTransferred 计数器")
	}
	// 原生 OpenVPN 出站也要豁免（载体由 mihomo 自己保活/重连），
	// 但**老路径的包泵不能豁免** —— 那条路的失败模式正是泵静默卡死。
	if !strings.Contains(src, "wb.NativeEgressActive()") {
		t.Fatal("原生 OpenVPN 出口没有豁免：载体自愈比重连快一个数量级，" +
			"整条重连就是用户禁止的「反复跳节点」")
	}
}
