package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 这个文件钉住 2026-12-01（0.2.95 真机日志 003553）三个问题的结构性前提。
//
// 那份日志里的现象与根因：
//
//	A. 「刷新节点扫一遍端点、测延迟又扫一遍、连接时还在扫」
//	   → 候选端点 29 个 × 端口 …（awg） 出现了 13 次；每次都是随机抽样重发现。
//	   → 端点的验证结果从来没有落盘，只记了「上一次赢的那个」。
//
//	B. 「OpenVPN 出口测延迟有没有误杀」
//	   → 48 个失败里 19 个是 `经 WARP 连接节点失败: context deadline exceeded`，
//	     那是我们拨不到节点（前置没通），节点自己毫不知情，却照样拉黑 10 分钟。
//
//	C. 「出口速度慢，尤其 OpenVPN」
//	   → WARP + OpenVPN **从未走 mihomo 原生出站**（9 次「数据面地址替换」、
//	     0 次原生），因为 Kotlin 那条分支还是老的 setTunFD(0)。
//
// 单测跑不出真机行为，但能把「哪条判据必须成立」钉死 —— 这三处一旦被
// 「顺手简化」，真机立刻回到同样的症状。

// TestVerifiedEndpointsAreReused 钉住问题 A：验证过的端点必须能落盘并复用到候选最前。
func TestVerifiedEndpointsAreReused(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}

	b.rememberVerified("awg", "8.6.112.92:2408", 2_890_000)
	b.rememberVerified("awg", "8.35.211.218:2408", 54_446_000)
	b.rememberVerified("wg", "8.6.112.50:2408", 0)

	// 必须是**真的写到磁盘**了：进程被杀后（真机上很常见）下一轮还要用。
	if _, err := os.Stat(b.verifiedPoolPath()); err != nil {
		t.Fatalf("端点池没有落盘: %v", err)
	}

	// 另起一个 backend 从磁盘读，模拟「重启 App 后的下一轮连接」。
	b2 := &warpBackend{workDir: dir}
	got := b2.loadVerified("awg", 8)
	if len(got) != 2 {
		t.Fatalf("awg 应读出 2 条，实得 %d：%v", len(got), got)
	}
	// 快的必须排前面：候选顺序直接决定「第几个握手就成功」。
	if got[0] != "8.35.211.218:2408" {
		t.Fatalf("最快的端点应排第一，实得 %v", got)
	}
	// 协议必须隔离：awg 的记录不能漏到 wg（同一台机器上 wg 未必可用）。
	if wgGot := b2.loadVerified("wg", 8); len(wgGot) != 1 {
		t.Fatalf("wg 应读出 1 条，实得 %d：%v", len(wgGot), wgGot)
	}
}

// TestVerifiedKeepsBestSpeed 钉住「同一端点前后两次差 44 倍」时不把好记录覆盖成坏的。
//
// 真机证据：8.35.211.218:2408 先测得 ≈54446 KB/s（达标），几分钟后再测得
// ≈1230 KB/s（判死）。若后一次覆盖前一次，这个端点会被永久记成慢端点。
func TestVerifiedKeepsBestSpeed(t *testing.T) {
	b := &warpBackend{workDir: t.TempDir()}
	b.rememberVerified("awg", "8.35.211.218:2408", 54_446_000)
	b.rememberVerified("awg", "8.35.211.218:2408", 1_230_000)

	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.verified) != 1 {
		t.Fatalf("同一端点不该产生两条记录，实得 %d", len(b.verified))
	}
	if b.verified[0].Bps != 54_446_000 {
		t.Fatalf("应保留历史最高速度，实得 %d", b.verified[0].Bps)
	}
}

// TestVerifiedPoolExpires 钉住「换网络后老端点不能永远排在队首」。
func TestVerifiedPoolExpires(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "endpoint-pool.json")
	stale := []verifiedEndpoint{{
		Addr:  "8.6.112.92:2408",
		Proto: "awg",
		Bps:   1_000_000,
		At:    time.Now().Add(-verifiedPoolTTL - time.Hour).Unix(),
	}}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	b := &warpBackend{workDir: dir}
	if got := b.loadVerified("awg", 8); len(got) != 0 {
		t.Fatalf("过期记录不该被复用，实得 %v", got)
	}
}

// TestCandidateListPutsVerifiedFirst 钉住问题 A 的另一半：缓存必须真的排到候选前面。
//
// 只落盘不重排的话，下一轮照样从随机抽样的池子开始扫 —— 缓存等于没写。
func TestCandidateListPutsVerifiedFirst(t *testing.T) {
	src := readWarpSource(t, "session.go")

	// 判据：candidates() 必须处理 PreferList，且是在 expandPools 之后重排。
	if !strings.Contains(src, "o.PreferList") {
		t.Fatal("candidates() 没有使用 PreferList：验证过的端点排不到候选前面")
	}
	if !strings.Contains(src, "端点复用缓存") {
		t.Fatal("缺少「端点复用缓存」这行日志：无法从真机日志判断缓存是否生效")
	}
	// 只重排、不排除：缓存集体失效时必须还能回落到池子，否则就是「一个都连不上」。
	if strings.Contains(src, "return head") {
		t.Fatal("不能用缓存替换候选池：缓存全失效时会没有可试的端点")
	}
}

// TestUnderlayFailureIsNotNodeFailure 钉住问题 B：前置没接通不能算节点失败。
//
// 真机日志里 19/48 个失败是 `经 WARP 连接节点失败: context deadline exceeded`。
// 那是我们拨不到节点，节点本身可能完全正常 —— 拉黑 10 分钟就是用户说的
// 「有些能用的节点被判超时了」。
func TestUnderlayFailureIsNotNodeFailure(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		// 我们拨不到节点：状态未知。
		{"经 WARP 连接节点失败: context deadline exceeded", true},
		{"经订阅节点 连接节点失败: context deadline exceeded", true},
		// 超时被打满：不是对端的结论。
		{"OpenVPN 握手失败: read hard reset response after 11 retransmits: context deadline exceeded", true},
		{"OpenVPN 握手失败: context deadline exceeded", true},
		{"OpenVPN 握手失败: i/o timeout", true},
		// 节点自己拒绝：这才是真死，必须记账。
		{"OpenVPN 握手失败: openvpn authentication failed: AUTH_FAILED", false},
		{"握手成功但未转发流量", false},
	}
	for _, c := range cases {
		got := isUnderlayFailure(errString(c.msg))
		if got != c.want {
			t.Errorf("isUnderlayFailure(%q) = %v，应为 %v", c.msg, got, c.want)
		}
	}
	if isUnderlayFailure(nil) {
		t.Error("nil 不是上游失败")
	}
}

// TestUpstreamTimeoutDoesNotMarkNode 钉住问题 B 的落点：
// 只有「节点自己拒绝」才 markOpenVPNFailed。
func TestUpstreamTimeoutDoesNotMarkNode(t *testing.T) {
	src := readEngineSource(t, "warpbackend.go")

	// 判据：TestOpenVPNNodes 里记账必须被 p.Upstream 挡住。
	if !strings.Contains(src, "if !p.Upstream {") {
		t.Fatal("节点失败记账没有区分上游失败：前置抖一下就会把整批节点拉黑")
	}
	if !strings.Contains(src, "未判定（前置未接通：") {
		t.Fatal("缺少「未判定」措辞：界面会把上游超时显示成节点失败")
	}
}

// TestWARPOpenVPNSharesSubscribeTunAddress 钉住问题 C：WARP + OpenVPN 必须走原生出站。
//
// 三处前提，缺一条原生分支就永远进不去：
//  1. Kotlin 那条分支不能在 WARP 模式下 setTunFD(0)（那是自研包泵时代的前提）；
//  2. tun 地址必须是 198.18.0.1/30（mihomo 的 tun.inet4-address 写死这个，
//     用 172.16.0.2 会被 gVisor 静默丢包）；
//  3. socksListen 不能是空串（引擎的判据是 tunFD > 0 && socksListen != ""）。
func TestWARPOpenVPNSharesSubscribeTunAddress(t *testing.T) {
	src := readServiceSource(t)

	// 找 WARP + OpenVPN 那条分支（注释里带 0.2.96 的锚点）。
	idx := strings.Index(src, "WARP 模式 + OpenVPN 出口（0.2.96")
	if idx < 0 {
		t.Fatal("找不到 WARP + OpenVPN 分支，Kotlin 侧结构已变")
	}
	branch := src[idx:]
	if end := strings.Index(branch, "} else if (openvpn) {"); end > 0 {
		branch = branch[:end]
	}

	if strings.Contains(branch, "e.setTunFD(0)") {
		t.Fatal("WARP + OpenVPN 仍在 setTunFD(0)：引擎拿不到 fd，原生出站永远进不去")
	}
	if !strings.Contains(branch, "forMihomo = true") {
		t.Fatal("WARP + OpenVPN 没走 orderMihomo 的地址/MTU 口径（需要 198.18.0.1/30 + 1280）")
	}
	if !strings.Contains(branch, "OPENVPN_WARP_BRIDGE_LISTEN") {
		t.Fatal("WARP + OpenVPN 没设前置 SOCKS 监听：引擎判据 socksListen != \"\" 不成立")
	}

	// 反过来：老路径那一支必须还在（isSubscription/openvpn 组合之外还要能退回）。
	if !strings.Contains(src, "OpenVPN 出口（老路径）") {
		t.Fatal("老路径兜底分支被删了：极端组合下会直接连不上")
	}
}

// TestBridgeAddrComesFromSession 钉住「传 127.0.0.1:0 必须把真实端口取回来」。
//
// 传 :0 让内核选端口是对的（避免上一轮监听从没收干净），但**必须**用
// InternalSocksAddr() 读回实际地址。直接用传进去的 "127.0.0.1:0" 喂给 mihomo，
// 它会去连 :0 —— 表现是「前置就绪、出口永远握不上手」。
func TestBridgeAddrComesFromSession(t *testing.T) {
	src := readEngineSource(t, "egress_native_warp_openvpn.go")

	if !strings.Contains(src, "baseSess.InternalSocksAddr()") {
		t.Fatal("没有从 Session 取回前置桥的真实端口")
	}
	if strings.Contains(src, "bridgeAddr := socksListen") {
		t.Fatal("把 \"127.0.0.1:0\" 直接当桥地址用了：mihomo 会去连 :0")
	}
	// 前置桥与「用户本地代理」必须是两个监听，不能互相顶掉。
	if !strings.Contains(src, "warpBridgeListen") {
		t.Fatal("前置桥没有独立常量：会和用户的本地代理配置互相占用")
	}
}

// TestWARPOpenVPNBridgeIsInternal 钉住「传 127.0.0.1:0 之后必须能读回端口」。
//
// 0.2.96 真机（日志 xhwarp-log-20261201-033208）的完整现场：
//
//	[tunnel] [warp] 本地 SOCKS5 已监听 127.0.0.1:38319（仅本机）
//	[engine] 连接失败: WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）
//
// 端口上一条日志刚印出来，下一条就说没拿到 —— 因为 Dial 只传了
// SocksRequired、漏了 SocksInternal，监听被记进 userLn，而 InternalSocksAddr()
// 只读 ln。3 个候选节点 × 3 轮，9 次全部倒在这一步，用户看到的是「点连接就失败」。
//
// 这条测试同时守两件事：
//  1. WARP 前置必须声明成内部监听（否则端口取不回来）；
//  2. 用户的「本地代理 / 局域网共享」必须另开（否则这个开关静默失效）。
func TestWARPOpenVPNBridgeIsInternal(t *testing.T) {
	src := readEngineSource(t, "egress_native_warp_openvpn.go")

	if !strings.Contains(src, "SocksInternal: true") {
		t.Fatal("WARP 前置桥没有声明 SocksInternal：监听会记进 userLn，" +
			"InternalSocksAddr() 恒为空 → 每次连接都报「没有拿到实际端口」")
	}
	// 该声明必须和 SocksRequired 在同一个 Dial 字面量里，不能只加在别处。
	// 距离上限放宽到 4 KB：两者之间隔着一整段说明注释，不能因为注释变长就误报。
	reqIdx := strings.Index(src, "SocksRequired: true")
	intIdx := strings.Index(src, "SocksInternal: true")
	if reqIdx < 0 || intIdx < 0 {
		t.Fatal("warp.Dial 的前置 SOCKS 参数不全")
	}
	if intIdx < reqIdx || intIdx-reqIdx > 4096 {
		t.Fatalf("SocksInternal 不在 SocksRequired 附近（相距 %d 字节）："+
			"可能加到了别的 Dial 调用上", intIdx-reqIdx)
	}

	// 面向用户的监听必须仍然单独开：改内部监听不能把「局域网共享」弄丢。
	if !strings.Contains(src, "ListenUserSocks") {
		t.Fatal("用户本地代理监听被删了：WARP + OpenVPN 下这个开关会静默失效")
	}
}

// errString 让小工具函数在测试里当 error 用。
type errString string

func (e errString) Error() string { return string(e) }

// readWarpSource 读 engine/warp 下的源码。
func readWarpSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("warp", name))
	if err != nil {
		t.Fatalf("读 warp/%s 失败: %v", name, err)
	}
	return string(b)
}

// readServiceSource 读 Kotlin 侧的 WarpVpnService。
func readServiceSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "app", "src", "main", "java",
		"com", "xiaohe", "vpn", "WarpVpnService.kt"))
	if err != nil {
		t.Fatalf("读 WarpVpnService.kt 失败: %v", err)
	}
	return string(b)
}
