package warp

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// 【0.2.110】fd 模式（系统 VPN / 纯 WARP）的上游择优。
//
// 真机 2026-12-03 两个时刻，同一台手机、同一份代码：
//
//	21:30 [tunnel] 8.35.211.62:2408 上游实测 ≈15646 KB/s，达标      ← 125 Mbps
//	23:10 [warp]   8.6.112.80:2408  上游实测 ≈610 KB/s，达标        ←   5 Mbps
//	23:10 [engine] 诊断：系统隧道 1 流 ≈ 82 KB/s，4 流 ≈ 568 KB/s   ← 用户真实路径
//
// 相差 25 倍，而连接路径**从来没有比过速度**：session.go 的择优块要求
// `tn.stack() != nil`，fd 模式下 TCP 由内核终止、进程内没有 netstack，
// 整段被跳过 → 取「第一个握手成功 + 松口径验证通过」的端点。用户看到的就是
// 「纯 WARP 以前三四百兆，现在三四十兆」，换哪个出口都救不了 —— 所有出口都
// 压在这条随机上游上（23:10 那份日志里 OpenVPN 出口 156 KB/s、mihomo 健康
// 检查全部超时、于是 60s 后被看门狗判死重连，就是这个原因）。
//
// 这里把「量上游」这件事从 fd 隧道里挪出来：临时把 tunFD 置 0，用同一个账号、
// 同一条出站网卡起一条 netstack 会话，握手后跑 4 条并发流。这个口径和用户真实
// 路径是同一量级（上面 610 KB/s ↔ 568 KB/s），足以分辨「这个端点 5 Mbps」
// 和「那个端点 125 Mbps」。
//
// 注意：它必须在**建立 fd 隧道之前**跑。同一个 WARP 账号同时在两条会话里
// 握手会让 Cloudflare 侧的 peer 状态来回切换，把刚建好的那条踢掉。

// endpointPick 是一次择优的结果。Bps=0 表示没量出来。
type endpointPick struct {
	Endpoint string
	Bps      int64
}

// goodEnoughBps 是「不用再往后比」的门槛：2 MB/s ≈ 16 Mbps。
// 到了这一档，再花 4s 量一个端点的收益远小于它带来的连接时长。
const goodEnoughBps int64 = 2_000_000

// dominantRatio 是「已经明显更快」的相对门槛：比当前最好的端点还快 3 倍就停。
//
// 为什么要有相对门槛：池子里的端点分两档（≈5 Mbps 的烂段、≈125 Mbps 的好段），
// 而 probeEndpointBudget 的下限意味着每个候选 2–3s。绝对门槛 2 MB/s 在整池都
// 只有几百 KB/s 时会逼着把 tries 全测完；先测到一个 3 倍于前者的，就没有再赌
// 下去的必要了。
const dominantRatio int64 = 3

// probeEndpointBudget 是单个端点的测速预算。
//
// 必须留够：speedProbeVia 内部单次拨号超时 5s，再加 800ms 预热与 2s 采样窗口。
// 0.2.108 那个「2.5s 复判」就是栽在这里（永远返回 0），别重犯。
const probeEndpointBudget = 8 * time.Second

// scanUnderlaySpeeds 在一批候选端点里量出最快的那个。
//
// known 是持久缓存里的「端点 → 实测吞吐」，用来避免每次连接都把量过的再量一遍。
// 返回的 Endpoint 形如 "ip:port"；一个都没量出来时 Bps=0 且 Endpoint 为空。
func scanUnderlaySpeeds(ctx context.Context, awg bool, cands []netip.Addr, port, tries int,
	budget time.Duration, known map[string]int64, report func(string)) endpointPick {

	if tries <= 0 || port <= 0 || len(cands) == 0 || budget <= 0 {
		return endpointPick{}
	}

	// 缓存里的第一候选已经够快：直接信，不再花 4s 复测（重连要快）。
	first := net.JoinHostPort(cands[0].String(), strconv.Itoa(port))
	if bps, ok := known[first]; ok && bps >= goodEnoughBps {
		return endpointPick{Endpoint: first, Bps: bps}
	}

	release, err := enterUnderlay(ctx)
	if err != nil {
		// 有别的底层操作在跑（例如刷新节点）。不抢，按原顺序连就是了。
		return endpointPick{}
	}
	defer release()

	savedFD := tunFD
	tunFD = 0
	defer func() { tunFD = savedFD }()

	// 把名额先花在不同 /24 上。真机 23:10 的 28 个候选来自 14 个 /24，但候选
	// 是随机洗过的，前 3 个很可能落在同一个 /24 —— 那些地址背后常常是同一台
	// 边缘设备，一起慢、一起快，比 3 个等于只比了 1 个。
	cands = spreadBySubnet(cands)

	deadline := time.Now().Add(budget)
	var best endpointPick
	measured := 0
	// 握手超时的候选不占满「实测测速名额」，但限制总握手轮数不超过 tries*2（或 6 个）
	// 且严格受 15s budget 封顶，避免前 3 个刚好碰到坏 IP 就放弃整轮择优。
	attempts := 0
	maxAttempts := tries * 2
	if maxAttempts < 6 {
		maxAttempts = 6
	}
	for _, ip := range cands {
		if measured >= tries || attempts >= maxAttempts || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		endpoint := net.JoinHostPort(ip.String(), strconv.Itoa(port))
		if bps, ok := known[endpoint]; ok && bps > 0 {
			// 已经有实测值，不必重复测。
			attempts++
			measured++
			if bps > best.Bps {
				best = endpointPick{Endpoint: endpoint, Bps: bps}
			}
			continue
		}
		attempts++
		bps, why := measureOneEndpoint(ctx, awg, endpoint)
		if bps > 0 {
			measured++
			if known != nil && bps > known[endpoint] {
				known[endpoint] = bps
			}
			report(fmt.Sprintf("上游择优：%s 实测 ≈%d KB/s", endpoint, bps/1024))
		} else {
			if why == "" {
				why = "未拿到下载字节"
			}
			report(fmt.Sprintf("上游择优：%s 测不出速度（%s，跳过）", endpoint, why))
		}
		prevBest := best.Bps
		if bps > best.Bps {
			best = endpointPick{Endpoint: endpoint, Bps: bps}
		}
		// 够快就停：绝对门槛（16 Mbps）或者相对门槛（比上一个赢家快 3 倍）。
		if bps >= goodEnoughBps || (prevBest > 0 && bps >= prevBest*dominantRatio) {
			break
		}
	}
	if best.Bps > 0 {
		report(fmt.Sprintf("上游择优：本轮最快 %s（≈%d KB/s）", best.Endpoint, best.Bps/1024))
	}
	return best
}

// measureOneEndpoint 起一条临时 netstack 会话量这个端点的吞吐。
// 调用方必须已经持有 underlay 门并把 tunFD 置 0，且不能已有同私钥的活跃隧道。
func measureOneEndpoint(ctx context.Context, awg bool, endpoint string) (int64, string) {
	tn, err := newWGTunnel(awg)
	if err != nil {
		return 0, fmt.Sprintf("建测速隧道失败: %v", err)
	}
	defer tn.Close()
	// 2s 够 Cloudflare 边缘（真机成功握手多在 0.3–1.2s）；给 3s 会让一台
	// 全部候选都超时的机器多花几十秒。
	if !tn.handshake(ctx, endpoint, 2*time.Second) {
		return 0, "握手 2s 超时"
	}
	return measureUnderlayBpsReason(ctx, tn, 4, probeEndpointBudget)
}

// spreadBySubnet 保留首元素（缓存里排最前的端点），其余按「第一次出现的
// 网段」交错展开，同网段的地址压到后面。仅用于择优取样的顺序，不丢候选。
func spreadBySubnet(in []netip.Addr) []netip.Addr {
	if len(in) <= 2 {
		return in
	}
	subnet := func(a netip.Addr) netip.Prefix {
		if a.Is4() {
			return netip.PrefixFrom(a, 24).Masked()
		}
		return netip.PrefixFrom(a, 48).Masked()
	}
	out := make([]netip.Addr, 0, len(in))
	out = append(out, in[0])
	seen := map[netip.Prefix]struct{}{subnet(in[0]): {}}
	later := make([]netip.Addr, 0, len(in))
	for _, a := range in[1:] {
		p := subnet(a)
		if _, dup := seen[p]; dup {
			later = append(later, a)
			continue
		}
		seen[p] = struct{}{}
		out = append(out, a)
	}
	return append(out, later...)
}
