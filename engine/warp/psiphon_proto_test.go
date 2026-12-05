package warp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	tc "github.com/Psiphon-Labs/psiphon-tunnel-core/psiphon"
)

// 2026-11-29 真机（0.2.87，日志 161513）：WARP 前置 + 赛风选日本，连上 10 秒后
// 自己断流，连续 5 次探测失败 → 出口不可达 → 自动重连，反复。
//
// 日志里的协议是 FRONTED-MEEK-OSSH：
//
//	[tunnel] Psiphon[ActiveTunnel] {"protocol":"FRONTED-MEEK-OSSH","region":"JP"}
//	[engine] 隧道连续 5 次探测失败且无数据流动：出口已不可达（可能被切断）
//
// 而同一次会话里能把 4 MB 数据跑完的新加坡，用的是 SSH / OSSH：
//
//	[tunnel] Psiphon[ActiveTunnel] {"protocol":"SSH"}
//	[tunnel] Psiphon[TotalBytesTransferred] {"received":4129167,...}
//
// FRONTED-MEEK 走的是 CDN 双向 relay：客户端 → CDN → 中继。每个字节都要经
// 一次 CDN 往返，且 CDN 对长连接有超时/重置策略 —— 日志里那串
//
//	Psiphon Warning: MeekConn.relayRoundTrip: unexpected status code: 404 instead of 200
//
// 就是 CDN 在掐。所以「连上了、但十几秒后整条隧道静默」正是它的典型表现，
// 不是网络抖动。
//
// 因此 connectPsiphon 路径（preferFastProtocols=true）必须把 MEEK 族整个排除，
// 只留直连的 OSSH / TLS-OSSH / SHADOWSOCKS-OSSH。
func TestConnectPathExcludesMeekProtocols(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Skipf("no client.config fixture: %v", err)
	}
	out, err := buildPsiphonConfigWithMode(string(raw), 0, t.TempDir(),
		"socks5://127.0.0.1:39203", "1.1.1.1", "JP", true, false)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithMode: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	arr, _ := parsed["LimitTunnelProtocols"].([]any)
	if len(arr) == 0 {
		t.Fatal("连接路径必须显式给出协议族，否则 client.config 里的 MEEK 会占坑")
	}
	for _, p := range arr {
		s, _ := p.(string)
		if strings.Contains(s, "MEEK") {
			t.Fatalf("连接路径不能留 MEEK 族（%s）：它走 CDN relay，"+
				"真机上连上十几秒后整条隧道静默（日志：MeekConn.relayRoundTrip 404）", s)
		}
	}
	// 必须至少留下一个真·直连协议，否则就等于一个候选都没有。
	hasDirect := false
	for _, p := range arr {
		s, _ := p.(string)
		if s == "OSSH" || s == "TLS-OSSH" || s == "SHADOWSOCKS-OSSH" {
			hasDirect = true
		}
	}
	if !hasDirect {
		t.Fatalf("必须保留至少一个直连 OSSH 族协议，实际：%v", arr)
	}
	if _, err := tc.LoadConfig([]byte(out)); err != nil {
		t.Fatalf("psiphon LoadConfig rejected config: %v", err)
	}

	// **光是写 LimitTunnelProtocols 是不够的** —— 这是本次最容易再踩的坑。
	//
	// tunnel-core 读的是 tactics 合并后的参数快照（controller.go:
	// `p := config.GetParameters().Get()`），而 tactics 下发的
	// LimitTunnelProtocols 会覆盖配置文件里的值（LimitTunnelProtocolsProbability
	// 默认 1.0）。不关 tactics，上面那份「只留三条直连协议」在真机上会被换回
	// client.config 的 8 条（含 4 条 MEEK），于是又挑到 FRONTED-MEEK-OSSH。
	//
	// 单测不跑 tactics，所以只断言 LimitTunnelProtocols 是绿的、真机却是坏的 ——
	// 这条断言就是为了堵住那个盲区。
	if v, _ := parsed["DisableTactics"].(bool); !v {
		t.Fatal("连接路径必须 DisableTactics=true：否则 tactics 会把 " +
			"LimitTunnelProtocols 覆盖回 client.config 的 8 条（含 MEEK），" +
			"真机上就会挑到 FRONTED-MEEK-OSSH 并在十几秒后静默断流")
	}
}

// 地区刷新 / 地区测延迟（RegionsOnly）**不能**用同一份收紧后的协议族。
//
// 那条路只需要「连上一次、问出地区列表 / 量一次往返」，MEEK 反而更能过封锁
// （CDN 域名不被墙）。用户日志里地区列表刷新成功、24 个地区测出 23 个，
// 靠的就是这条宽松路径。收紧它是 net negative。
func TestRegionsPathKeepsMeekProtocols(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Skipf("no client.config fixture: %v", err)
	}
	// RegionsOnly 传 preferFastProtocols=false。
	out, err := buildPsiphonConfigWithMode(string(raw), 0, t.TempDir(),
		"socks5://127.0.0.1:39203", "1.1.1.1", "JP", false, false)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithMode: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// 不写 LimitTunnelProtocols 就是放行 client.config 的全部协议（含 MEEK）。
	// 注意断言口径：client.config **本身**就有 8 条含 MEEK，所以这里不能断言
	// 「没有 MEEK」，而要断言「没有被连接路径那套收紧逻辑波及」——
	// 一旦被波及就会塌成 3 条直连协议，MEEK 全没了，地区刷新/测延迟能过的
	// 场景会大幅变少。
	if v, ok := parsed["LimitTunnelProtocols"]; ok {
		arr, _ := v.([]any)
		if len(arr) <= 3 {
			t.Fatalf("地区路径被连接路径的收紧逻辑波及了（只剩 %d 条）：%v", len(arr), arr)
		}
	}
	if v, _ := parsed["DisableTactics"].(bool); v {
		t.Fatal("地区路径不应 DisableTactics：它要靠 tactics 拿服务器列表，且需要 MEEK 过封锁")
	}
}

// 上游是订阅节点（UnderlaySocks 非空）时，preferFastProtocols 也必须是 true。
//
// 订阅模式下这条 SSH 隧道同样承载全部用户流量，MEEK 的 CDN relay 一样会掐。
// 但注意：订阅前置必须同时 DisableTactics（否则协议族被裁成 INPROXY-WEBRTC-*，
// 见 TestPsiphonConfigUpstreamProxyDisablesTactics），两件事互不替代。
func TestSubscriptionPathAlsoExcludesMeek(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Skipf("no client.config fixture: %v", err)
	}
	out, err := buildPsiphonConfigWithMode(string(raw), 0, t.TempDir(),
		"socks5://127.0.0.1:32925", "1.1.1.1", "SG", true, true)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithMode: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	arr, _ := parsed["LimitTunnelProtocols"].([]any)
	for _, p := range arr {
		s, _ := p.(string)
		if strings.Contains(s, "MEEK") {
			t.Fatalf("订阅前置也不能留 MEEK：%s", s)
		}
	}
	if v, _ := parsed["DisableTactics"].(bool); !v {
		t.Fatal("订阅前置必须同时 DisableTactics（有 UpstreamProxyURL）")
	}
}

// TestSubscriptionPsiphonSocksOnlyPoolConfig 钉住「订阅模式 + 赛风走 mihomo tun」的 Psiphon 配置契约：
// 1. 不传 PacketTunnelTunFileDescriptor（与 TunnelPoolSize=1 解绑）；
// 2. TunnelPoolSize=3、SSHChannelWindowSize=128（4 MiB 通道窗口）、LocalSocksProxyPort 显式端口；
// 3. psiphon-tunnel-core tc.LoadConfig 解析无报错；
// 4. 保留 WARP packet tunnel 路径 TunnelPoolSize=1 不受影响。
func TestSubscriptionPsiphonSocksOnlyPoolConfig(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Skipf("no client.config fixture: %v", err)
	}
	subOut, err := buildPsiphonConfigWithSocks(
		string(raw), 0, t.TempDir(), "socks5://127.0.0.1:18080", "1.1.1.1", "JP",
		true, true,
		psiphonSocksConfig{enabled: true, socksPort: 18081, poolSize: 3, chanWindow: 128},
	)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithSocks: %v", err)
	}
	if _, err := tc.LoadConfig([]byte(subOut)); err != nil {
		t.Fatalf("psiphon LoadConfig rejected SOCKS-pool config: %v\n%s", err, subOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(subOut), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, has := parsed["PacketTunnelTunFileDescriptor"]; has {
		t.Fatalf("SocksOnly 模式不应设置 PacketTunnelTunFileDescriptor: %v", parsed["PacketTunnelTunFileDescriptor"])
	}
	if got, _ := parsed["TunnelPoolSize"].(float64); got != 3 {
		t.Fatalf("TunnelPoolSize = %v，want 3", parsed["TunnelPoolSize"])
	}
	if got, _ := parsed["SSHChannelWindowSize"].(float64); got != 128 {
		t.Fatalf("SSHChannelWindowSize = %v，want 128", parsed["SSHChannelWindowSize"])
	}
	if got, _ := parsed["LocalSocksProxyPort"].(float64); got != 18081 {
		t.Fatalf("LocalSocksProxyPort = %v，want 18081", parsed["LocalSocksProxyPort"])
	}

	// 验证 WARP / packet tunnel 旧契约完好无损。
	warpOut, err := buildPsiphonConfigWithMode(string(raw), 42, t.TempDir(),
		"socks5://127.0.0.1:39203", "1.1.1.1", "SG", true, false)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithMode(WARP): %v", err)
	}
	var warpParsed map[string]any
	if err := json.Unmarshal([]byte(warpOut), &warpParsed); err != nil {
		t.Fatalf("unmarshal warp: %v", err)
	}
	if got, _ := warpParsed["TunnelPoolSize"].(float64); got != 1 {
		t.Fatalf("WARP packet tunnel TunnelPoolSize = %v，want 1", warpParsed["TunnelPoolSize"])
	}
	if got, _ := warpParsed["PacketTunnelTunFileDescriptor"].(float64); got != 42 {
		t.Fatalf("WARP PacketTunnelTunFileDescriptor = %v，want 42", warpParsed["PacketTunnelTunFileDescriptor"])
	}
}
