package engine

// 原生 OpenVPN 出口的连接编排（0.2.92）。
//
// 数据面本身由 mihomo 的 `type: openvpn` 出站接管（见 egress_native_openvpn.go
// 与 subout/config.go 的 EgressSpec）。本文件只负责**连接期**的三件事，对应
// 电脑版 connect.go 里 openvpnWarmupWindow 那一套：
//
//	① 懒触发的握手要有人推第一把（warmupOpenVPN）
//	② 握手失败要能换节点（fallback 组 + 显式 Set）
//	③ 换节点时只能动「前置组」，不能动出口组
//
// **为什么①必须有**：mihomo 的 openvpn 出站不在 ApplyConfig 时握手，
// 它在第一次 DialContext 里 `o.run(ctx)` 才开始（adapter/outbound/openvpn.go:301）。
// 而 tun 入站对一次拨号只等 5s，出站自己的 handshake-timeout 是 30s
// —— 所以「刚连上时的前几个请求必然失败」是设计使然，不是故障。
// 电脑版 connect.go:1081 的 warmupOpenVPN 就是为此存在的：反复发请求，
// 每次失败都在推进同一次握手，直到它真的carry 起来。
//
// 不做这一步的后果（电脑版注释原文）："a healthy relay never linked and the
// connect rotated through the whole candidate list reporting handshake timeout"。
//
// ④ 起来之后要把出口 IP / 属地报给界面：原生出口的流量在 mihomo 内部，
// 宿主栈的 /meta 探测看不到它（那是物理网卡），必须经 mixed-port 查一次。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

const (
	// nativeOpenVPNWarmupWindow 是一个节点拿到多久去完成握手。
	// = handshake-timeout + 2s 余量，与电脑版 openvpnWarmupWindow 同一口径：
	// 出站自己在 handshake-timeout 之后就放弃了，等更久只是延迟换下一个。
	nativeOpenVPNWarmupWindow = time.Duration(nativeOpenVPNHandshakeTimeout+2) * time.Second

	// nativeOpenVPNWarmupReqTimeout 是单次预热请求的上限。
	//
	// 必须**大于**出站自己的握手上限才有效：4s 会让每次请求都在握手中间被取消，
	// 重试又从零开始，健康的中继永远握不上（电脑版原注释记录了这个坑，
	// 当时现象正是"整份候选列表都报握手超时"）。
	nativeOpenVPNWarmupReqTimeout = 12 * time.Second

	// nativeOpenVPNWarmupRetryGap 是两次预热请求的间隔。
	nativeOpenVPNWarmupRetryGap = time.Second
)

// nativeEgressAltCount 是一次连接里除首选外还渲染几个备选中继。
//
// 定 2 的理由：连接期最多试 3 个节点（老路径同口径），"首选 + 2 备选" 正好
// 对齐这个预算，不用改结构就能覆盖电脑版那套 `openvpnMaxAttempts` 的前三次。
// 再加就是三个完全没握过手的出站占着配置，收益递减。
const nativeEgressAltCount = 2

// nativeEgressCandidates 是一次连接里渲染进配置的出口候选。
type nativeEgressCandidates struct {
	// Spec 是交给 subout.BuildConfig 的出口定义（含备选）。
	Spec *subout.EgressSpec
	// NodeIDs 与渲染顺序一一对应：NodeIDs[0] = 首选，[1..] = 各备选。
	//
	// **保存 ID 而不是名字**：换节点要动的是「出口组里选哪个出口」，
	// 而「记录哪个节点在跑」用的是 VPN Gate 的节点 ID（失败记忆、界面显示
	// 都按 ID）。两者必须分开存，混用就是 0.2.92 修掉的那个 bug。
	NodeIDs []string
}

// buildNativeOpenVPNEgress 从候选节点里挑出前几个**配置可用**的，渲染成出口。
//
// 「能用」只判配置层面（.ovpn 能解析、有 remote / 内联 ca、dev=tun）——
// 真正的连通性交给内核的懒握手 + warmupNativeOpenVPN 验证。这里不做任何
// 网络探测：订阅模式下此刻系统 VPN 已经建立、本进程 socket 被排除在 VPN 外，
// 探测只能打到物理网卡，证明不了出口。
//
// 一次渲染多个（首选 + nativeEgressAltCount 个备选）而不是只渲染一个，
// 是为了让「换中继」不必重建配置 —— 依据见 subout 里 egressAltSuffix 的注释。
func (b *warpBackend) buildNativeOpenVPNEgress(
	ids []string, frontMTU int, report func(string),
) (*nativeEgressCandidates, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("OpenVPN 出口已开启，但没有可用的节点配置" +
			"（到设置 → OpenVPN 出口 → 刷新节点列表）")
	}
	capMTU := nativeOpenVPNMTUFor(frontMTU)
	want := 1 + nativeEgressAltCount
	cfgs := make([]warp.OpenVPNConfig, 0, want)
	nodeIDs := make([]string, 0, want)
	var lastErr error
	for _, id := range ids {
		if len(cfgs) >= want {
			break
		}
		raw := b.VPNGateNodeConfig(id)
		if raw == "" {
			report(fmt.Sprintf("节点 %s 的配置不在缓存里，跳过", id))
			continue
		}
		cfg, err := warp.ParseOpenVPNConfig(raw)
		if err != nil {
			lastErr = fmt.Errorf("节点 %s 的配置无法解析: %w", id, err)
			report(lastErr.Error())
			continue
		}
		// 先单独校验一次能不能作为原生出口（dev=tun、有 ca、有 remote），
		// 免得把一个注定失败的配置塞进备选列表。
		if _, err := nativeOpenVPNProxy(cfg, capMTU); err != nil {
			lastErr = fmt.Errorf("节点 %s 不能作为原生出口: %w", id, err)
			report(lastErr.Error())
			continue
		}
		cfgs = append(cfgs, cfg)
		nodeIDs = append(nodeIDs, id)
	}
	if len(cfgs) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("候选节点里没有一份可用的 .ovpn 配置")
		}
		return nil, lastErr
	}
	reportOpenVPNMTU(frontMTU, capMTU, cfgs[0].Proto, report)
	spec, expandedIDs, err := nativeOpenVPNEgressWithAlts(cfgs, nodeIDs, false, frontMTU)
	if err != nil {
		return nil, err
	}
	return &nativeEgressCandidates{Spec: spec, NodeIDs: expandedIDs}, nil
}

// reportOpenVPNMTU 把 MTU 的账打进日志 —— 排查「连上了但只有几百 KB/s」时，
// 这一行能直接看出外层包会不会分片。
func reportOpenVPNMTU(frontMTU, capMTU int, proto string, report func(string)) {
	if report == nil {
		return
	}
	front := frontMTU
	if front <= 0 {
		front = nativeOpenVPNFrontMTUDefault
	}
	if normalizeOVPNProto(proto) != "udp" {
		report(fmt.Sprintf("出口 MTU：前置 %d（TCP 中继用内核默认 1500，由前置栈切段）", front))
		return
	}
	if capMTU <= 0 {
		report(fmt.Sprintf("出口 MTU：前置 %d 太小，不压出口 MTU（分片风险高，建议改用 TCP 中继）", front))
		return
	}
	report(fmt.Sprintf("出口 MTU：前置 %d − 封装 %d = %d（外层满包 %d ≤ %d，不分片）",
		front, nativeOpenVPNUDPOverhead, capMTU, capMTU+69, front))
}

// warmupNativeOpenVPN 反复触发出口出站的拨号，直到它真的能转发一个请求。
//
// 成功即返回 nil；窗口内一直失败返回最后一次错误（调用方据此换节点）。
// 取消（用户点断开）立刻返回 ctx 的错误，不拖住收尾流程。
//
// **0.2.98 起优先走内核 API**（`/proxies/{name}/delay`），而不是「经 mixed-port
// 发 HTTP 请求」。这不是为了好看，是因为两条路的**判据完全不同**：
//
//	mixed-port 请求：mihomo 的入站给一次拨号 5s（C.DefaultTCPTimeout），
//	                 并且 retry(10 次) 会在这个 5s 里反复重拨。真机日志里
//	                 「每次恰好 5 秒、32 秒窗口一次都没成功」就是它 ——
//	                 一次都等不满，握手再健康也可能被判死。
//	API delay：      超时由**我们**传（15s），只拨一次，失败时还能把内核的
//	                 原始错误文本拿回来（"openvpn authentication failed"、
//	                 "UDP is not supported" 之类）。
//
// 而且 delay 用的目标是**字面 IP**（http://1.1.1.1/），绕开 DNS：
// 出口还没起来时，解析一个域名本身就要经这条出口，那是一个先有鸡还是先有蛋
// 的死结，只会把失败伪装成「握手超时」。
func (b *warpBackend) warmupNativeOpenVPN(
	ctx context.Context, apiPort, mixedPort int, exitName, label string,
	report func(string),
) error {
	if apiPort > 0 && exitName != "" {
		err, unavailable := b.warmupNativeViaAPI(ctx, apiPort, exitName, label, report)
		if err == nil {
			return nil
		}
		if !unavailable {
			return err
		}
		report("出口 delay API 不可用，改用 mixed-port 探测…")
	}
	return b.warmupNativeViaMixedPort(ctx, mixedPort, label, report)
}

// warmupNativeViaAPI 用内核的 /proxies/{name}/delay 拉一次真实转发。
//
// 返回值 unavailable=true 表示「这个接口用不了」（连不上/404），调用方应该
// 回落到 mixed-port；否则 err 就是这次出口的真实失败原因。
func (b *warpBackend) warmupNativeViaAPI(
	ctx context.Context, apiPort int, exitName, label string, report func(string),
) (err error, unavailable bool) {
	// 单次预算 15s：VPN Gate 的握手实测 4.8–12.5s（见 handshakeWindow 注释），
	// 15s 能覆盖健康节点的长尾，又不会把一个死节点拖满整个窗口。
	const perTry = 15 * time.Second
	// 目标是字面 IP：不依赖 DNS（见函数注释）。
	const probeURL = "http://1.1.1.1/"
	deadline := time.Now().Add(nativeOpenVPNWarmupWindow)
	started := time.Now()
	tries := 0
	var lastMsg string
	for time.Now().Before(deadline) {
		if cerr := ctx.Err(); cerr != nil {
			return cerr, false
		}
		tries++
		msg, delay, derr := subout.ProbeProxyDelay(apiPort, exitName, probeURL, int(perTry/time.Millisecond))
		if derr != nil {
			// 连不上控制器 / 没有这个 proxy：接口不可用，交给回落路径。
			return derr, true
		}
		if delay > 0 {
			report(fmt.Sprintf(
				"OpenVPN 出口已开始转发（%s，第 %d 次探测，%ds，%dms）",
				label, tries, int(time.Since(started).Seconds()), delay))
			return nil, false
		}
		lastMsg = msg
		if tries%3 == 0 {
			report(fmt.Sprintf("OpenVPN 出口握手中…（%ds，第 %d 次）%s",
				int(time.Since(started).Seconds()), tries, tailMsg(lastMsg)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err(), false
		case <-time.After(nativeOpenVPNWarmupRetryGap):
		}
	}
	if lastMsg == "" {
		lastMsg = "窗口内没有一次探测完成"
	}
	return fmt.Errorf("出口在 %s 内没能开始转发: %s", nativeOpenVPNWarmupWindow, lastMsg), false
}

// tailMsg 截短内核返回的错误，避免一行日志被证书/路径刷满。
func tailMsg(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return "：" + s
}

// warmupNativeViaMixedPort 是老的探测方式：经 mixed-port 发一个明文 HTTP 请求。
//
// 保留它只作为 API 不可用时的兜底。它的致命限制见 warmupNativeOpenVPN 的注释：
// 入站的 5s 上限 + retry(10 次) 会把「握手需要更久」误判成「节点死了」。
func (b *warpBackend) warmupNativeViaMixedPort(
	ctx context.Context, mixedPort int, label string, report func(string),
) error {
	if mixedPort <= 0 {
		return fmt.Errorf("内核 mixed-port 未就绪，无法预热出口")
	}
	proxyURL, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(mixedPort))
	if err != nil {
		return err
	}
	cli := &http.Client{
		Timeout: nativeOpenVPNWarmupReqTimeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
	}
	// 用明文 HTTP：出口只需要证明它能转发字节，走 TLS 只是给每次尝试多付一个
	// RTT 的握手时间（电脑版同样是 generate_204 的明文请求）。
	const target = "http://1.1.1.1/"

	deadline := time.Now().Add(nativeOpenVPNWarmupWindow)
	started := time.Now()
	attempts := 0
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempts++
		resp, gerr := cli.Get(target)
		if gerr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent ||
				(resp.StatusCode >= 200 && resp.StatusCode < 500) {
				report(fmt.Sprintf(
					"OpenVPN 出口已开始转发（%s，第 %d 次探测，%ds）",
					label, attempts, int(time.Since(started).Seconds())))
				return nil
			}
			gerr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		lastErr = gerr
		// 每 3 次报一行：窗口内大约 30 行以内，既能看到在推进，又不会刷屏。
		if attempts%3 == 0 {
			report(fmt.Sprintf("OpenVPN 出口握手中…（%ds，第 %d 次）",
				int(time.Since(started).Seconds()), attempts))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(nativeOpenVPNWarmupRetryGap):
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("窗口内没有任何请求完成")
	}
	return fmt.Errorf("出口在 %s 内没能开始转发: %w", nativeOpenVPNWarmupWindow, lastErr)
}

// verifyNativeOpenVPNEgress 在连接期把出口真正拉起来，必要时换中继。
//
// 循环结构对齐电脑版 connect.go 的 openvpnMaxAttempts（一个中继在 warmup
// 窗口内没能开始转发，就换下一个；全部失败才判整次连接失败）。
//
// **换中继的方式与电脑版不同，但是等价的**：
//
//	电脑版  opts.openvpnNode = &node; startAndVerify(...)
//	        —— 每个组合重建整份配置 + 重启内核
//	手机端  PUT /proxies/订阅出口 {"name": "openvpn-exit~1"}
//	        —— 换的是配置里**已经渲染好**的备选出口
//
// 必须这样做的原因见 subout 里 egressAltSuffix 的注释：mihomo 重载配置时
// 不关闭旧 proxy 实例（tunnel.UpdateProxies 只是整体替换 map），而原生
// openvpn 出站的 runCtx 不挂在配置生命周期上 —— 重载一次就泄漏一条永远在
// 跑的旧隧道 + 两组 ticker。手机端一次会话可能要换好几个中继，泄漏会累积。
//
// 而备选出口是**惰性**的（不拨号就不握手、不起 goroutine），所以预渲染
// 2 个备选的代价接近零，却能做到「不重建配置就换中继」。
func (b *warpBackend) verifyNativeOpenVPNEgress(
	ctx context.Context, apiPort, mixedPort int, cands *nativeEgressCandidates,
	report func(string),
) error {
	if cands == nil || len(cands.NodeIDs) == 0 {
		return fmt.Errorf("没有可用的 OpenVPN 节点")
	}
	var lastErr error
	for i, nodeID := range cands.NodeIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 当前这个候选在配置里的出口名（首选 openvpn-exit，备选 openvpn-exit~N）。
		exitName, ok := cands.AltName(i)
		if !ok {
			report(fmt.Sprintf("OpenVPN 出口：没有第 %d 个候选出口，停止尝试", i))
			break
		}
		if i > 0 {
			// 换到第 i 个备选出口。名字规则与 subout.NativeEgressAltName 一致。
			if err := b.switchNativeEgressExit(apiPort, exitName); err != nil {
				report(fmt.Sprintf("OpenVPN 出口：切到备选出口「%s」失败（%v），继续下一个",
					exitName, err))
				lastErr = err
				continue
			}
			report(fmt.Sprintf("OpenVPN 出口：换中继节点「%s」再试（%d/%d）…",
				nodeID, i+1, len(cands.NodeIDs)))
			// 切完之后必须甩掉旧连接：select 组只影响新建连接，出口的载体
			// 是一条长连接，不主动断就会继续挂在**旧出口**上（subout 里
			// CloseAllConnections 的注释记录过这个真机坑）。
			subout.CloseAllConnections(apiPort)
		}
		err := b.warmupNativeOpenVPN(ctx, apiPort, mixedPort, exitName, nodeID, report)
		if err == nil {
			b.markNativeEgressReady(nodeID)
			return nil
		}
		lastErr = err
		report(fmt.Sprintf("OpenVPN 出口：中继 %s 未能起来（%v）", nodeID, err))
		b.markOpenVPNFailed(nodeID)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有尝试任何节点")
	}
	return fmt.Errorf("试了 %d 个 OpenVPN 中继都没能开始转发（最后一个错误：%w）",
		len(cands.NodeIDs), lastErr)
}

// markNativeEgressReady 记录「原生出口已经真的在转发」，并刷新出口信息。
//
// 与老路径的区别：老路径的 ExitIP 是包泵在隧道内实测出来的（它自己拥有 tun，
// 能用服务器下发的地址发 HTTPS）。原生出口把这一切封装在 mihomo 里，所以唯一的
// 观测口是**经 mixed-port 查一次** —— 那条路径 =
//
//	本地 SOCKS → 出口组 → openvpn 出站 → 前置组 → 订阅节点 → VPN Gate → 目标
//
// 也就是用户流量的同一条路，查到的 IP 就是用户真正的出口。
func (b *warpBackend) markNativeEgressReady(nodeID string) {
	b.mu.Lock()
	b.subEgressKind = "openvpn"
	b.subExitNodeID = nodeID
	// **必须同时清掉上一次会话的出口信息**：这回的出口换了一个中继，
	// 上一轮的 IP / 属地已经无效。不清的话，界面上会先显示一个「上一轮的
	// 国家」好几秒，直到异步查询回来 —— 看起来像「连了日本却显示韩国」。
	// 每次换中继也会再走一遍这里，所以它同时是「换完清空」的那个点。
	b.subEgressIP = ""
	b.subEgressCountry = ""
	ports := b.subPorts
	b.mu.Unlock()
	b.clearOpenVPNFailure(nodeID)
	if ports == nil || ports.mixed <= 0 {
		return
	}
	// 异步查：这一刻连接已经可用，不该让出口信息查询（最多几秒）挡住「已连接」。
	go func(mixed int) {
		info, err := subout.FetchEgressInfo(mixed, 10*time.Second)
		if err != nil || info.IP == "" {
			return
		}
		b.mu.Lock()
		// 端口没变才写：中途断开/重连会把 subPorts 换掉，写进旧会话的出口是错的。
		if b.subPorts != nil && b.subPorts.mixed == mixed {
			b.subEgressIP = info.IP
			if info.Country != "" {
				b.subEgressCountry = info.Country
			}
		}
		b.mu.Unlock()
	}(ports.mixed)
}

// AltName 返回第 i 个候选在配置里对应的出口名（i=0 是首选）。
func (c *nativeEgressCandidates) AltName(i int) (string, bool) {
	if c == nil || i < 0 || i >= len(c.NodeIDs) {
		return "", false
	}
	if i == 0 {
		return subout.OpenVPNEgressName, true
	}
	return subout.NativeEgressAltName(i), true
}

// switchNativeEgressExit 让出口组改用另一个出口实例（换中继）。
//
// 动的是**出口组**（"订阅出口"），成员是 openvpn-exit / openvpn-exit~1 / ~2：
// 每一个都是真的 OpenVPN 出口，只是连的中继不同。这与「切到前置节点」是
// 两回事 —— 0.2.92 最早那一版就是拿 VPN Gate 的节点 ID 去切「订阅节点」组，
// 而那个组的成员是订阅节点名，两者根本不是同一命名空间，切换必然 404。
func (b *warpBackend) switchNativeEgressExit(apiPort int, exitName string) error {
	if apiPort <= 0 {
		return fmt.Errorf("内核 API 未就绪")
	}
	return subout.SwitchGroup(apiPort, "订阅出口", exitName)
}
